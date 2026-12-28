package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

const (
	unitSchemaVersion        = 1
	ruleNonRootAgentSetting  = "non-root-agent-settings"
	ruleReadOnlyVerb         = "verb-is-read-only"
	ruleAgentSettingsHistory = "agent-settings-history"
	ruleAgentSettingsFile    = "agent-settings-file"
	agentSettingsJournalSub  = "agent-settings"
	journalDirName           = "journal"
	hostLockFileName         = "host.lock"
	// sourcesCheckedOn20261220 is the LastVerified date of explain sources
	// that were last checked on 20 December 2026.
	sourcesCheckedOn20261220 = "2026-12-20"
	// modesCheckedOn is the day on which the pages about the modes of the agent
	// programs were read.
	modesCheckedOn = "2026-12-24"
)

type unitPlanWire struct {
	SchemaVersion int `json:"schema_version"`
	contract.Plan
	Login *loginWire `json:"login,omitempty"`
}

type unitStatusWire struct {
	SchemaVersion int `json:"schema_version"`
	contract.Status
	Login *loginWire `json:"login,omitempty"`
	// KeptCopies are copies of what files held after a command and do not hold
	// now.
	KeptCopies []engine.KeptCopy `json:"kept_copies,omitempty"`
}

type unitVerifyWire struct {
	SchemaVersion int `json:"schema_version"`
	contract.Result
	// LastRun is the last apply, for a part that compares itself with it.
	LastRun contract.RunID `json:"last_run,omitempty"`
}

type unitApplyWire struct {
	SchemaVersion int              `json:"schema_version"`
	Unit          contract.UnitID  `json:"unit"`
	Applied       bool             `json:"applied"`
	Outcome       contract.Outcome `json:"outcome"`
	Plan          contract.Plan    `json:"plan"`
	Login         *loginWire       `json:"login,omitempty"`
}

type unitRevertWire struct {
	SchemaVersion int              `json:"schema_version"`
	Unit          contract.UnitID  `json:"unit"`
	Applied       bool             `json:"applied,omitempty"`
	Reverted      bool             `json:"reverted,omitempty"`
	Outcome       contract.Outcome `json:"outcome,omitempty"`
	Reason        string           `json:"reason,omitempty"`
	Targets       []string         `json:"targets,omitempty"`
}

func wireAgentSettingsUnit(unit *cobra.Command, opts Options, f *sharedFlags) {
	for _, v := range unitVerbs() {
		cmd := &cobra.Command{
			Use:   v.String(),
			Short: fmt.Sprintf("%s the %s unit", v, contract.UnitAgentSettings),
			Args:  cobra.NoArgs,
		}
		var login string
		if v == contract.VerbPlan || v == contract.VerbApply {
			cmd.Flags().StringVar(&login, flagLoginUsedBy, "", "say who uses this login: agents-only or person")
		}
		switch v {
		case contract.VerbPlan:
			cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
				return runAgentSettingsPlan(cmd, opts, f, login)
			})
		case contract.VerbApply:
			cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
				return runAgentSettingsApply(cmd, opts, f, login)
			})
			wireRootApply(cmd, opts, f, func() RootSelection {
				return RootSelection{Units: []contract.UnitID{contract.UnitAgentSettings}, Config: f.config}
			})
		case contract.VerbVerify:
			cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
				return runAgentSettingsVerify(cmd, opts, f)
			})
		case contract.VerbRevert:
			cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
				return runAgentSettingsRevert(cmd, opts, f)
			})
		case contract.VerbStatus:
			cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
				return runAgentSettingsStatus(cmd, opts, f)
			})
		case contract.VerbExplain:
			cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
				return runAgentSettingsExplain(cmd, f)
			})
		}
		unit.AddCommand(cmd)
	}
}

func buildAgentSettingsUnit(opts Options) (*agentsettings.GnomeNotificationsUnit, agentsettings.NotificationProvider, string, func() int, error) {
	osName := opts.AgentSettingsOS
	if osName == "" {
		osName = runtime.GOOS
	}
	geteuid := opts.AgentSettingsGeteuid
	if geteuid == nil {
		geteuid = os.Geteuid
	}
	prov := opts.AgentSettingsProvider
	if prov == nil {
		gp := linux.NewGSettingsProvider()
		gp.LookupEnv = func(k string) (string, bool) {
			v := opts.Getenv(k)
			return v, v != ""
		}
		gp.Geteuid = geteuid
		if opts.gsettings != nil {
			opts.gsettings(gp)
		}
		prov = gp
	}
	u, err := agentsettings.NewGnomeNotifications(agentsettings.GnomeNotificationsOptions{
		OS:       osName,
		Provider: prov,
		Geteuid:  geteuid,
	})
	if err != nil {
		return nil, nil, "", nil, fmt.Errorf("create agent-settings unit: %w", err)
	}
	return u, prov, osName, geteuid, nil
}

func formatUnitPlan(p contract.Plan, previewOnlyNote bool) string {
	b := make([]byte, 0, 256)
	b = fmt.Appendf(b, "Unit %s\nPlan %s (%s)", p.Unit, p.ID, p.Digest)
	if p.Outcome != nil {
		b = fmt.Appendf(b, "\nOutcome %s", *p.Outcome)
		if len(p.BlockedBy) > 0 {
			b = fmt.Appendf(b, " (%s)", strings.Join(p.BlockedBy, "; "))
		}
	}
	for _, ch := range p.Changes {
		b = fmt.Appendf(b, "\n  %s %s (risk %s)", ch.Action, ch.Target, ch.Risk)
	}
	if previewOnlyNote {
		b = append(b, "\nPreview only; pass --apply to make changes."...)
	}
	return string(b)
}

func runAgentSettingsPlan(cmd *cobra.Command, opts Options, f *sharedFlags, login string) error {
	if f.apply {
		return NewRefusal("plan-is-read-only", errors.New("plan does not accept --apply"))
	}
	r, _, p, err := planAgentSettings(cmd, opts, f, login, false)
	if err != nil {
		return err
	}
	return r.writePlan(cmd, p, false)
}

// planAgentSettings settles the answer and plans with it. It asks only when ask
// is set and a person is at the terminal.
func planAgentSettings(cmd *cobra.Command, opts Options, f *sharedFlags, login string, ask bool) (*agentSettingsRun, contract.Unit, contract.Plan, error) {
	r, err := openAgentSettings(cmd.Context(), opts, f)
	if err != nil {
		return nil, nil, contract.Plan{}, err
	}
	if err := r.answer(cmd, login, ask); err != nil {
		return nil, nil, contract.Plan{}, err
	}
	u, p, err := r.plan(cmd.Context())
	return r, u, p, err
}

// writePlan shows a plan. With next it says how to make the changes.
func (r *agentSettingsRun) writePlan(cmd *cobra.Command, p contract.Plan, next bool) error {
	text := formatUnitPlan(p, false) + r.describe()
	if next {
		text += "\nPreview only; pass --apply to make changes."
		if r.home != "" {
			text += "\n  " + r.applyCommand()
		}
	}
	if err := configRenderer(cmd, r.flags.json).WriteResult(unitPlanWire{SchemaVersion: unitSchemaVersion, Plan: p, Login: r.wire()}, text); err != nil {
		return fmt.Errorf("write agent-settings plan: %w", err)
	}
	if len(p.Changes) > 0 {
		warnAgentSettingsFolders(cmd, r.opts)
	}
	return nil
}

func newAgentSettingsEngine(ctx context.Context, opts Options, prov agentsettings.NotificationProvider) (*engine.Engine, error) {
	if opts.AgentSettingsEngine != nil {
		return opts.AgentSettingsEngine(prov)
	}
	stateDir := planStateDir(opts)
	if stateDir == "" {
		return nil, errors.New("cannot resolve private state directory for user engine (HOME or XDG_STATE_HOME not set)")
	}
	j := recoveryJournal{
		unit:     contract.UnitAgentSettings,
		dir:      agentSettingsJournal(stateDir),
		hostLock: filepath.Join(stateDir, hostLockFileName),
		stateDir: stateDir,
		providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderGSettings: prov,
		},
	}
	// Before the state folder is made, so that a refusal changes nothing.
	if err := refuseLooseFolders(j); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	return newUserEngine(ctx, opts, j)
}

func agentSettingsJournal(stateDir string) string {
	return filepath.Join(stateDir, journalDirName, agentSettingsJournalSub)
}

// warnAgentSettingsFolders adds to a preview that the change cannot start yet.
func warnAgentSettingsFolders(cmd *cobra.Command, opts Options) {
	if stateDir := planStateDir(opts); stateDir != "" {
		warnLooseFolders(cmd, agentSettingsJournal(stateDir))
	}
}

func runAgentSettingsApply(cmd *cobra.Command, opts Options, f *sharedFlags, login string) error {
	if f.apply {
		if _, _, _, geteuid, err := buildAgentSettingsUnit(opts); err != nil {
			return err
		} else if geteuid() == 0 {
			return NewRefusal(ruleNonRootAgentSetting, agentsettings.ErrGnomeNotificationsRoot)
		}
	}
	r, u, p, err := planAgentSettings(cmd, opts, f, login, true)
	if err != nil {
		return err
	}
	if !f.apply {
		return r.writePlan(cmd, p, true)
	}
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped && len(p.Changes) == 0 {
		wire := unitApplyWire{
			SchemaVersion: unitSchemaVersion,
			Unit:          u.ID(),
			Applied:       false,
			Outcome:       contract.OutcomeSkipped,
			Plan:          p,
			Login:         r.wire(),
		}
		out := configRenderer(cmd, f.json)
		if werr := out.WriteResult(wire, formatUnitPlan(p, false)+r.describe()); werr != nil {
			return fmt.Errorf("write agent-settings skipped result: %w", werr)
		}
		return r.openStep()
	}
	eng, err := newAgentSettingsEngine(cmd.Context(), opts, r.prov)
	if err != nil {
		return err
	}
	if err := eng.RecordAccountBaseline(cmd.Context(), u); err != nil {
		return rootStepError(err)
	}
	var choice engine.DriftChoice
	if r.answered {
		// The preview shows a desktop setting that somebody changed since. It must
		// not hold back the answer, which decides whether the programs ask.
		choice = engine.DriftReapply
	}
	if err := eng.ApplyWithDrift(cmd.Context(), u, p, choice); err != nil {
		if engine.ExitCode(err) == contract.ExitRecoveryBlocks {
			return rootStepError(err)
		}
		if errors.Is(err, contract.ErrApplyPreflight) && errors.Is(err, agentsettings.ErrPlanDrifted) {
			return NewError(ClassDrift, fmt.Errorf("nothing was changed, because something is not as this command found it at its start. Run the command again: %w", err))
		}
		if !errors.Is(err, contract.ErrApplyPreflight) {
			// The checks before the first change found these folders missing, so this
			// run made them. The files in them went back, so they are empty.
			agentsettings.RemoveFolders(r.newFolders)
		}
		if errors.Is(err, agentsettings.ErrGnomeNotificationsRoot) ||
			errors.Is(err, agentsettings.ErrGnomeNotificationsLocked) ||
			errors.Is(err, agentsettings.ErrGnomeNotificationsDrift) {
			return NewRefusal(ruleNonRootAgentSetting, err)
		}
		return rootStepError(err)
	}
	r.done = true
	outcome := contract.OutcomeVerified
	if len(r.notSetUp()) > 0 {
		outcome = contract.OutcomeDeferred
	}
	wire := unitApplyWire{
		SchemaVersion: unitSchemaVersion,
		Unit:          u.ID(),
		Applied:       true,
		Outcome:       outcome,
		Plan:          p,
		Login:         r.wire(),
	}
	plain := fmt.Sprintf("Applied %s (%s): %s", u.ID(), p.ID, outcome) + r.describe()
	out := configRenderer(cmd, f.json)
	if err := out.WriteResult(wire, plain); err != nil {
		return fmt.Errorf("write agent-settings apply result: %w", err)
	}
	return r.openStep()
}

// openStep fails when wskit left a program alone that is there. The result names
// it, and a person has to act.
func (r *agentSettingsRun) openStep() error {
	if len(r.notSetUp()) > 0 {
		return NewError(ClassPersonMustAct, errResultReported)
	}
	return nil
}

func runAgentSettingsVerify(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	if f.apply {
		return NewRefusal(ruleReadOnlyVerb, errors.New("verify does not accept --apply"))
	}
	r, u, p, err := checkAgentSettings(cmd, opts, f)
	if err != nil {
		return err
	}
	res, err := u.Verify(cmd.Context(), p)
	if err != nil {
		return fmt.Errorf("verify agent-settings: %w", err)
	}
	if left := r.notSetUp(); len(left) > 0 {
		res.Outcome = contract.OutcomeFailed
		res.Checks = append(res.Checks, contract.CheckResult{Name: agentsettings.CheckPrograms, Detail: strings.Join(left, " ")})
	}
	b := make([]byte, 0, 256)
	b = fmt.Appendf(b, "Unit %s: %s", res.Unit, res.Outcome)
	for _, ch := range res.Checks {
		label := statusLabelPass
		if res.Outcome == contract.OutcomeSkipped {
			label = statusLabelSkip
		} else if !ch.OK {
			label = statusLabelFail
		}
		b = fmt.Appendf(b, "\n  %s %s: %s", label, ch.Name, ch.Detail)
	}
	wire := unitVerifyWire{SchemaVersion: unitSchemaVersion, Result: res}
	out := configRenderer(cmd, f.json)
	if err := out.WriteResult(wire, string(b)+r.describe()); err != nil {
		return fmt.Errorf("write agent-settings verify result: %w", err)
	}
	switch res.Outcome {
	case contract.OutcomeStale:
		return NewError(ClassDrift, errResultReported)
	case contract.OutcomeFailed:
		return NewError(ClassFailed, errResultReported)
	default:
		return nil
	}
}

func runAgentSettingsStatus(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	if f.apply {
		return NewRefusal(ruleReadOnlyVerb, errors.New("status does not accept --apply"))
	}
	r, u, p, err := checkAgentSettings(cmd, opts, f)
	if err != nil {
		return err
	}
	st, err := u.Status(cmd.Context())
	if err != nil {
		return fmt.Errorf("agent-settings status: %w", err)
	}
	if st.Drift == nil {
		st.Drift = []string{}
	}
	needs := " is not as the answer needs it"
	if !r.answered {
		needs = " does not have what wskit stores for the login of a person"
	}
	for _, ch := range p.Changes {
		if filepath.IsAbs(ch.Target) && ch.Action != contract.ActionNone {
			st.Applied = false
			st.Drift = append(st.Drift, ch.Target+needs)
		}
	}
	nothing := p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped
	st.Applied = st.Applied && !nothing && len(r.notSetUp()) == 0
	b := make([]byte, 0, 128)
	b = fmt.Appendf(b, "Unit %s: applied=%v", st.Unit, st.Applied)
	for _, d := range st.Drift {
		b = fmt.Appendf(b, "\n  drift: %s", d)
	}
	wire := unitStatusWire{SchemaVersion: unitSchemaVersion, Status: st, Login: r.wire()}
	out := configRenderer(cmd, f.json)
	if err := out.WriteResult(wire, string(b)+r.describe()); err != nil {
		return fmt.Errorf("write agent-settings status: %w", err)
	}
	return nil
}

// checkAgentSettings plans for verify and status. They compare with what an apply
// would store now, and that also is so before the question has an answer.
func checkAgentSettings(cmd *cobra.Command, opts Options, f *sharedFlags) (*agentSettingsRun, contract.Unit, contract.Plan, error) {
	r, err := openAgentSettings(cmd.Context(), opts, f)
	if err != nil {
		return nil, nil, contract.Plan{}, err
	}
	if err := r.answer(cmd, "", false); err != nil {
		return nil, nil, contract.Plan{}, err
	}
	r.checking = true
	u, p, err := r.plan(cmd.Context())
	return r, u, p, err
}

func hasChangingAppliedOp(rec contract.Receipt) bool {
	for _, ch := range rec.Changes {
		if ch.Action != contract.ActionNone {
			return true
		}
	}
	return false
}

func decodeReceiptFile(path string) (contract.Receipt, error) {
	data, err := os.ReadFile(path) //nolint:gosec // user's own journal receipt
	if err != nil {
		return contract.Receipt{}, fmt.Errorf("read receipt %q: %w", filepath.Base(path), err)
	}
	var rec contract.Receipt
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return contract.Receipt{}, fmt.Errorf("corrupt receipt %q: %w", filepath.Base(path), err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return contract.Receipt{}, fmt.Errorf("corrupt receipt %q: trailing data", filepath.Base(path))
	}
	if rec.RunID == "" || rec.Unit == "" || !rec.Outcome.Valid() {
		return contract.Receipt{}, fmt.Errorf("corrupt receipt %q: missing required fields", filepath.Base(path))
	}
	return rec, nil
}

func validateReceiptBackups(journalDir string, rec contract.Receipt) error {
	for _, ch := range rec.Changes {
		if ch.Action == contract.ActionNone || ch.Backup == "" {
			continue
		}
		runID, fileName, ok := strings.Cut(string(ch.Backup), ":")
		if !ok || fileName == "" || fileName == "." || fileName == ".." || strings.ContainsAny(fileName, "/\\") {
			return fmt.Errorf("corrupt backup reference %q in receipt %s", ch.Backup, rec.RunID)
		}
		if err := platform.ValidateRunID(contract.RunID(runID)); err != nil {
			return fmt.Errorf("invalid backup run ID in %q: %w", ch.Backup, err)
		}
		p := filepath.Join(journalDir, "backups", runID, fileName)
		data, err := os.ReadFile(p) //nolint:gosec // user's own journal backup
		if err != nil {
			return fmt.Errorf("read backup %q for receipt %s: %w", ch.Backup, rec.RunID, err)
		}
		if _, err := linux.DecodeGSettingsSnapshot(data); err != nil {
			return fmt.Errorf("corrupt backup %q for receipt %s: %w", ch.Backup, rec.RunID, err)
		}
	}
	return nil
}

// loadLatestAgentSettingsReceipt resolves the latest un-reverted verified
// agent-settings apply receipt from the user journal. Unreadable or corrupt
// receipt files (or corrupt referenced backups) fail closed with an error.
// When no history exists, when the only recorded apply was a no-op, or when
// the latest verified operation was already a revert, it returns an empty
// receipt (0 targets) instead of inventing fallback mutations.
func loadLatestAgentSettingsReceipt(opts Options) (contract.Receipt, error) {
	empty := contract.Receipt{Unit: contract.UnitAgentSettings}
	stateDir := planStateDir(opts)
	if stateDir == "" {
		return empty, nil
	}
	journalDir := agentSettingsJournal(stateDir)
	receiptsPath := filepath.Join(journalDir, "receipts")
	entries, err := os.ReadDir(receiptsPath)
	if errors.Is(err, fs.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return contract.Receipt{}, fmt.Errorf("read agent-settings receipt history: %w", err)
	}

	type indexedReceipt struct {
		name    string
		receipt contract.Receipt
	}
	var verified []indexedReceipt
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		rec, derr := decodeReceiptFile(filepath.Join(receiptsPath, entry.Name()))
		if derr != nil {
			return contract.Receipt{}, derr
		}
		if rec.Unit != contract.UnitAgentSettings || rec.Outcome != contract.OutcomeVerified {
			continue
		}
		verified = append(verified, indexedReceipt{name: entry.Name(), receipt: rec})
	}
	slices.SortFunc(verified, func(a, b indexedReceipt) int {
		if cmp := b.receipt.Time.Compare(a.receipt.Time); cmp != 0 {
			return cmp
		}
		return strings.Compare(b.name, a.name)
	})
	for _, item := range verified {
		if engine.IsRevertRunID(item.receipt.RunID) {
			return empty, nil
		}
		if hasChangingAppliedOp(item.receipt) {
			if err := validateReceiptBackups(journalDir, item.receipt); err != nil {
				return contract.Receipt{}, err
			}
			return item.receipt, nil
		}
	}
	return empty, nil
}

// revertFiles undoes the runs of agent-settings when one of them wrote a file.
// It is the undo that every other part has. handled is false when no run did.
func revertFiles(cmd *cobra.Command, opts Options, f *sharedFlags) (handled bool, err error) {
	r, err := openAgentSettings(cmd.Context(), opts, f)
	if err != nil && r == nil {
		return true, err
	}
	// An error of the stored answer does not matter here: the undo itself looks
	// whether the file is as wskit left it.
	recorded := !errors.Is(r.historyErr, engine.ErrUndoNotAvailable) && !errors.Is(r.historyErr, engine.ErrSettingsUnknown)
	if r.home == "" || !recorded || (r.historyErr == nil && len(r.history.Files) == 0) {
		return false, nil
	}
	err = runRecovery(cmd, recoverySelection{opts: opts, flags: f, part: contract.UnitAgentSettings}, partUndoCommand(contract.UnitAgentSettings))
	if ExitCodeFor(err) == contract.ExitDriftFound && r.applied() == agentsettings.LoginAgentsOnly {
		return true, NewError(ClassDrift, fmt.Errorf("%w\nThe agent programs write these files themselves. To take only the modes without questions out, and keep everything else, run `%s %s %s --%s %s --%s`",
			err, programName, contract.UnitAgentSettings, contract.VerbApply, flagLoginUsedBy, agentsettings.LoginPerson, flagApply))
	}
	if ExitCodeFor(err) == contract.ExitDriftFound {
		return true, NewError(ClassDrift, fmt.Errorf("%w\nThe agent programs write these files themselves. docs/agent-settings.md lists what wskit writes in each file, so you can take only that out by hand", err))
	}
	return true, err
}

// leftToUndo says whether an earlier undo left something that can go back now, such
// as the desktop settings when the desktop was gone. A journal that cannot tell has
// nothing left here.
func (s recoverySelection) leftToUndo(ctx context.Context) bool {
	left, err := s.undoLeft(ctx)
	return err == nil && left
}

// undoLeft is leftToUndo with the error of a journal that cannot tell.
func (s recoverySelection) undoLeft(ctx context.Context) (bool, error) {
	journals, err := s.journals()
	if err != nil || len(journals) == 0 {
		return false, err
	}
	inspector, err := s.inspector()
	if err != nil {
		return false, err
	}
	p, err := engine.PreviewUndo(ctx, journals[0].dir, journals[0].access(inspector))
	if err != nil {
		return false, fmt.Errorf("look at the undo of %s: %w", s.part, err)
	}
	return p.Action != engine.RecoveryNothing, nil
}

func runAgentSettingsRevert(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	if handled, err := revertFiles(cmd, opts, f); handled {
		return err
	}
	u, prov, _, geteuid, err := buildAgentSettingsUnit(opts)
	if err != nil {
		return err
	}
	rep, err := u.Check(cmd.Context())
	if err != nil {
		return fmt.Errorf("check agent-settings before revert: %w", err)
	}
	part := recoverySelection{opts: opts, flags: f, part: contract.UnitAgentSettings}
	if !rep.Applicable {
		// The desktop can be gone after an apply that changed its settings. The undo of
		// the account says that they stay, and what to do when the desktop is back. For a
		// journal that cannot be read it gives the error.
		if left, err := part.undoLeft(cmd.Context()); err != nil || left {
			return runRecovery(cmd, part, partUndoCommand(contract.UnitAgentSettings))
		}
		plain := fmt.Sprintf("Unit %s revert skipped: %s", u.ID(), rep.SkipReason)
		out := configRenderer(cmd, f.json)
		if werr := out.WriteResult(unitRevertWire{
			SchemaVersion: unitSchemaVersion,
			Unit:          u.ID(),
			Outcome:       contract.OutcomeSkipped,
			Reason:        rep.SkipReason,
		}, plain); werr != nil {
			return fmt.Errorf("write agent-settings revert skip: %w", werr)
		}
		return nil
	}
	receipt, err := loadLatestAgentSettingsReceipt(opts)
	if err != nil {
		return NewRefusal(ruleAgentSettingsHistory, err)
	}
	targets := make([]string, 0, len(receipt.Changes))
	for _, ch := range slices.Backward(receipt.Changes) {
		if ch.Action != contract.ActionNone {
			targets = append(targets, ch.Target)
		}
	}
	if len(targets) == 0 && part.leftToUndo(cmd.Context()) {
		return runRecovery(cmd, part, partUndoCommand(contract.UnitAgentSettings))
	}
	if !f.apply {
		plain := fmt.Sprintf("Unit %s revert preview (0 target(s)): nothing to revert.\nPreview only; pass --apply to revert.", u.ID())
		if len(targets) > 0 {
			plain = fmt.Sprintf("Unit %s revert preview (%d target(s)): %s\nPreview only; pass --apply to revert.",
				u.ID(), len(targets), strings.Join(targets, ", "))
		}
		out := configRenderer(cmd, f.json)
		if werr := out.WriteResult(unitRevertWire{
			SchemaVersion: unitSchemaVersion,
			Unit:          u.ID(),
			Applied:       false,
			Targets:       targets,
		}, plain); werr != nil {
			return fmt.Errorf("write agent-settings revert preview: %w", werr)
		}
		if len(targets) > 0 {
			warnAgentSettingsFolders(cmd, opts)
		}
		return nil
	}
	if geteuid() == 0 {
		return NewRefusal(ruleNonRootAgentSetting, agentsettings.ErrGnomeNotificationsRoot)
	}
	eng, err := newAgentSettingsEngine(cmd.Context(), opts, prov)
	if err != nil {
		return err
	}
	if err := eng.Revert(cmd.Context(), u, receipt); err != nil {
		if engine.ExitCode(err) == contract.ExitRecoveryBlocks {
			return rootStepError(err)
		}
		if errors.Is(err, agentsettings.ErrGnomeNotificationsRoot) ||
			errors.Is(err, agentsettings.ErrGnomeNotificationsLocked) ||
			errors.Is(err, agentsettings.ErrGnomeNotificationsDrift) {
			return NewRefusal(ruleNonRootAgentSetting, err)
		}
		return rootStepError(err)
	}
	reverted := len(targets) > 0
	plain := fmt.Sprintf("Unit %s revert: nothing to revert.", u.ID())
	if reverted {
		plain = fmt.Sprintf("Reverted %s GNOME notification settings", u.ID())
	}
	out := configRenderer(cmd, f.json)
	if err := out.WriteResult(unitRevertWire{
		SchemaVersion: unitSchemaVersion,
		Unit:          u.ID(),
		Reverted:      reverted,
		Targets:       targets,
	}, plain); err != nil {
		return fmt.Errorf("write agent-settings revert result: %w", err)
	}
	return nil
}

func runAgentSettingsExplain(cmd *cobra.Command, f *sharedFlags) error {
	if f.apply {
		return NewRefusal(ruleReadOnlyVerb, errors.New("explain does not accept --apply"))
	}
	exp := contract.Explain{
		SchemaVersion: unitSchemaVersion,
		Subject:       contract.UnitAgentSettings.String(),
		What: "Sets up Claude Code, Codex, Grok and agy for one login, and the GNOME notification settings of a Linux desktop. " +
			"It asks once who uses the login. If only agents use it, the programs run commands without a question first. " +
			"If a person uses it, or nobody answered, wskit stores the asking mode of each program and leaves a mode that it did not write.",
		Why: "An agent alone in a login has nobody to ask. In the login of a person, a question before a command protects that person's files. " +
			"The GNOME settings keep notifications of the desktop off the lock screen.",
		Options: []string{"login_used_by=person", "login_used_by=agents-only", "show-in-lock-screen=false", "gnome-settings-daemon enable=false"},
		Default: json.RawMessage(`{"login_used_by":"person","show-in-lock-screen":false,"gnome-settings-daemon-enable":false}`),
		Risk:    "high with login_used_by=agents-only, otherwise low",
		Undo: "Run wskit agent-settings apply --login-used-by person --apply to put the earlier modes back and keep the rest. " +
			"Run wskit agent-settings revert to undo everything that agent-settings changed.",
		ManualEquivalent: "docs/agent-settings.md lists the settings of each program. For the desktop: gsettings set org.gnome.desktop.notifications show-in-lock-screen false && gsettings set org.gnome.desktop.notifications.application:/org/gnome/desktop/notifications/application/gnome-settings-daemon/ enable false",
		Sources: []contract.ExplainSource{
			{
				URL:          "https://docs.gtk.org/gio/class.Settings.html",
				Purpose:      "GSettings schema and key behaviour on GNOME desktops",
				LastVerified: sourcesCheckedOn20261220,
			},
			{
				URL:          "https://code.claude.com/docs/en/permission-modes",
				Purpose:      "modes of Claude Code, and the one in which it starts",
				LastVerified: modesCheckedOn,
			},
			{
				URL:          "https://github.com/openai/codex/blob/main/codex-rs/core/config.schema.json",
				Purpose:      "approval settings of Codex, and who answers its questions",
				LastVerified: modesCheckedOn,
			},
			{
				URL:          "https://docs.x.ai/build/features/permissions",
				Purpose:      "modes of Grok, and the one in which it starts",
				LastVerified: modesCheckedOn,
			},
			{
				URL:          "https://antigravity.google/docs/cli/modes",
				Purpose:      "modes of agy, and how the asking mode is stored",
				LastVerified: modesCheckedOn,
			},
		},
	}
	plain := fmt.Sprintf("%s\nWhat: %s\nWhy: %s\nRisk: %s\nUndo: %s\nManual: %s",
		exp.Subject, exp.What, exp.Why, exp.Risk, exp.Undo, exp.ManualEquivalent)
	out := configRenderer(cmd, f.json)
	if err := out.WriteResult(exp, plain); err != nil {
		return fmt.Errorf("write agent-settings explain: %w", err)
	}
	return nil
}
