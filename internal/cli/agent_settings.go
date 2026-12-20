package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

const (
	unitSchemaVersion       = 1
	ruleNonRootAgentSetting = "non-root-agent-settings"
	ruleReadOnlyVerb        = "verb-is-read-only"
	agentSettingsJournalSub = "agent-settings"
	journalDirName          = "journal"
	hostLockFileName        = "host.lock"
)

type unitPlanWire struct {
	SchemaVersion int `json:"schema_version"`
	contract.Plan
}

type unitStatusWire struct {
	SchemaVersion int `json:"schema_version"`
	contract.Status
}

type unitVerifyWire struct {
	SchemaVersion int `json:"schema_version"`
	contract.Result
}

type unitApplyWire struct {
	SchemaVersion int              `json:"schema_version"`
	Unit          contract.UnitID  `json:"unit"`
	Applied       bool             `json:"applied"`
	Outcome       contract.Outcome `json:"outcome"`
	Plan          contract.Plan    `json:"plan"`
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
		switch v {
		case contract.VerbPlan:
			cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
				return runAgentSettingsPlan(cmd, opts, f)
			})
		case contract.VerbApply:
			cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
				return runAgentSettingsApply(cmd, opts, f)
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

func runAgentSettingsPlan(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	if f.apply {
		return NewRefusal("plan-is-read-only", errors.New("plan does not accept --apply"))
	}
	u, _, osName, _, err := buildAgentSettingsUnit(opts)
	if err != nil {
		return err
	}
	p, err := u.Preview(cmd.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: osName},
	})
	if err != nil {
		return fmt.Errorf("preview agent-settings: %w", err)
	}
	wire := unitPlanWire{SchemaVersion: unitSchemaVersion, Plan: p}
	out := configRenderer(cmd, f.json)
	if err := out.WriteResult(wire, formatUnitPlan(p, false)); err != nil {
		return fmt.Errorf("write agent-settings plan: %w", err)
	}
	return nil
}

func newAgentSettingsEngine(opts Options, prov agentsettings.NotificationProvider) (*engine.Engine, error) {
	if opts.AgentSettingsEngine != nil {
		return opts.AgentSettingsEngine(prov)
	}
	stateDir := planStateDir(opts)
	if stateDir == "" {
		return nil, errors.New("cannot resolve private state directory for user engine (HOME or XDG_STATE_HOME not set)")
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	cont, err := linux.NewContainment()
	if err != nil {
		return nil, fmt.Errorf("create user containment: %w", err)
	}
	eng, err := engine.New(engine.Options{
		JournalDir:  filepath.Join(stateDir, journalDirName, agentSettingsJournalSub),
		HostLock:    filepath.Join(stateDir, hostLockFileName),
		Scope:       contract.ScopeUser,
		Containment: cont,
		Inspector:   linux.NewProcessInspector(),
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderGSettings: prov,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create user engine: %w", err)
	}
	return eng, nil
}

func runAgentSettingsApply(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	u, prov, osName, geteuid, err := buildAgentSettingsUnit(opts)
	if err != nil {
		return err
	}
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: osName}}
	if !f.apply {
		p, perr := u.Preview(cmd.Context(), in)
		if perr != nil {
			return fmt.Errorf("preview agent-settings: %w", perr)
		}
		wire := unitPlanWire{SchemaVersion: unitSchemaVersion, Plan: p}
		out := configRenderer(cmd, f.json)
		if werr := out.WriteResult(wire, formatUnitPlan(p, true)); werr != nil {
			return fmt.Errorf("write agent-settings preview: %w", werr)
		}
		return nil
	}
	if geteuid() == 0 {
		return NewRefusal(ruleNonRootAgentSetting, agentsettings.ErrGnomeNotificationsRoot)
	}
	p, err := u.Preview(cmd.Context(), in)
	if err != nil {
		return fmt.Errorf("preview agent-settings before apply: %w", err)
	}
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped && len(p.Changes) == 0 {
		wire := unitApplyWire{
			SchemaVersion: unitSchemaVersion,
			Unit:          u.ID(),
			Applied:       false,
			Outcome:       contract.OutcomeSkipped,
			Plan:          p,
		}
		out := configRenderer(cmd, f.json)
		if werr := out.WriteResult(wire, formatUnitPlan(p, false)); werr != nil {
			return fmt.Errorf("write agent-settings skipped result: %w", werr)
		}
		return nil
	}
	eng, err := newAgentSettingsEngine(opts, prov)
	if err != nil {
		return err
	}
	if err := eng.Apply(cmd.Context(), u, p); err != nil {
		if errors.Is(err, agentsettings.ErrGnomeNotificationsRoot) ||
			errors.Is(err, agentsettings.ErrGnomeNotificationsLocked) ||
			errors.Is(err, agentsettings.ErrGnomeNotificationsDrift) {
			return NewRefusal(ruleNonRootAgentSetting, err)
		}
		return rootStepError(err)
	}
	wire := unitApplyWire{
		SchemaVersion: unitSchemaVersion,
		Unit:          u.ID(),
		Applied:       true,
		Outcome:       contract.OutcomeVerified,
		Plan:          p,
	}
	plain := fmt.Sprintf("Applied %s (%s): %s", u.ID(), p.ID, contract.OutcomeVerified)
	out := configRenderer(cmd, f.json)
	if err := out.WriteResult(wire, plain); err != nil {
		return fmt.Errorf("write agent-settings apply result: %w", err)
	}
	return nil
}

func runAgentSettingsVerify(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	if f.apply {
		return NewRefusal(ruleReadOnlyVerb, errors.New("verify does not accept --apply"))
	}
	u, _, osName, _, err := buildAgentSettingsUnit(opts)
	if err != nil {
		return err
	}
	p, err := u.Preview(cmd.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: osName}})
	if err != nil {
		return fmt.Errorf("preview agent-settings for verify: %w", err)
	}
	res, err := u.Verify(cmd.Context(), p)
	if err != nil {
		return fmt.Errorf("verify agent-settings: %w", err)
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
	if err := out.WriteResult(wire, string(b)); err != nil {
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
	u, _, _, _, err := buildAgentSettingsUnit(opts)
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
	b := make([]byte, 0, 128)
	b = fmt.Appendf(b, "Unit %s: applied=%v", st.Unit, st.Applied)
	for _, d := range st.Drift {
		b = fmt.Appendf(b, "\n  drift: %s", d)
	}
	wire := unitStatusWire{SchemaVersion: unitSchemaVersion, Status: st}
	out := configRenderer(cmd, f.json)
	if err := out.WriteResult(wire, string(b)); err != nil {
		return fmt.Errorf("write agent-settings status: %w", err)
	}
	return nil
}

type directStateRevertTx struct {
	provider agentsettings.NotificationProvider
	backups  map[contract.BackupRef][]byte
}

func (*directStateRevertTx) WriteFile(context.Context, string, []byte, os.FileMode, contract.Owner) error {
	return errors.New("file writes unsupported in direct state revert")
}

func (*directStateRevertTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, os.FileMode, contract.Owner) error {
	return errors.New("templates unsupported in direct state revert")
}

func (*directStateRevertTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error {
	return errors.New("blocks unsupported in direct state revert")
}

func (*directStateRevertTx) RemoveBlock(context.Context, string, contract.BlockID) error {
	return errors.New("blocks unsupported in direct state revert")
}

func (*directStateRevertTx) Remove(context.Context, string) error {
	return errors.New("remove unsupported in direct state revert")
}

func (*directStateRevertTx) Package(context.Context, contract.PackageState) error {
	return errors.New("packages unsupported in direct state revert")
}

func (*directStateRevertTx) Service(context.Context, contract.ServiceState) error {
	return errors.New("services unsupported in direct state revert")
}

func (*directStateRevertTx) UserGroup(context.Context, contract.UserGroupState) error {
	return errors.New("groups unsupported in direct state revert")
}

func (*directStateRevertTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{}, errors.New("checks unsupported in direct state revert")
}

func (*directStateRevertTx) Emit(contract.Event) {}

func (*directStateRevertTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("run unsupported in direct state revert")
}

func (t *directStateRevertTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	if err := p.Write(ctx, key, want); err != nil {
		return fmt.Errorf("write state %s: %w", key, err)
	}
	return nil
}

func (t *directStateRevertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	if t.backups == nil {
		return nil, false
	}
	data, ok := t.backups[ref]
	return data, ok
}

func fallbackAgentSettingsReceipt() contract.Receipt {
	prefix := string(contract.ProviderGSettings) + ":"
	return contract.Receipt{
		RunID:   contract.RunID("revert-fallback"),
		Unit:    contract.UnitAgentSettings,
		Time:    time.Now().UTC(),
		Outcome: contract.OutcomeVerified,
		Changes: []contract.AppliedChange{
			{
				Change: contract.Change{
					Target: prefix + string(platform.GSettingsKeyNotificationsShowInLockScreen),
					Action: contract.ActionSet,
					Risk:   contract.RiskLow,
				},
			},
			{
				Change: contract.Change{
					Target: prefix + string(platform.GSettingsKeyNotificationsSettingsDaemonEnable),
					Action: contract.ActionSet,
					Risk:   contract.RiskLow,
				},
			},
		},
	}
}

func loadLatestAgentSettingsReceipt(opts Options) (contract.Receipt, map[contract.BackupRef][]byte) {
	stateDir := planStateDir(opts)
	if stateDir == "" {
		return fallbackAgentSettingsReceipt(), nil
	}
	receiptsPath := filepath.Join(stateDir, journalDirName, agentSettingsJournalSub, "receipts")
	entries, err := os.ReadDir(receiptsPath)
	if err != nil {
		return fallbackAgentSettingsReceipt(), nil
	}
	var latest contract.Receipt
	found := false
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(receiptsPath, entry.Name())) //nolint:gosec // user's own journal receipt
		if rerr != nil {
			continue
		}
		var rec contract.Receipt
		if json.Unmarshal(data, &rec) != nil || rec.Unit != contract.UnitAgentSettings || rec.Outcome != contract.OutcomeVerified || len(rec.Changes) == 0 {
			continue
		}
		if !found || rec.Time.After(latest.Time) {
			latest = rec
			found = true
		}
	}
	if !found {
		return fallbackAgentSettingsReceipt(), nil
	}
	backups := map[contract.BackupRef][]byte{}
	for _, ch := range latest.Changes {
		if ch.Backup == "" {
			continue
		}
		runID, fileName, ok := strings.Cut(string(ch.Backup), ":")
		if !ok || runID == "" || fileName == "" || strings.Contains(fileName, "/") {
			continue
		}
		p := filepath.Join(stateDir, journalDirName, agentSettingsJournalSub, "backups", runID, fileName)
		if data, rerr := os.ReadFile(p); rerr == nil { //nolint:gosec // user's own journal backup
			backups[ch.Backup] = data
		}
	}
	return latest, backups
}

func runAgentSettingsRevert(cmd *cobra.Command, opts Options, f *sharedFlags) error {
	u, prov, _, geteuid, err := buildAgentSettingsUnit(opts)
	if err != nil {
		return err
	}
	rep, err := u.Check(cmd.Context())
	if err != nil {
		return fmt.Errorf("check agent-settings before revert: %w", err)
	}
	if !rep.Applicable {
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
	receipt, backups := loadLatestAgentSettingsReceipt(opts)
	if !f.apply {
		targets := make([]string, 0, len(receipt.Changes))
		for _, ch := range slices.Backward(receipt.Changes) {
			if ch.Action != contract.ActionNone {
				targets = append(targets, ch.Target)
			}
		}
		plain := fmt.Sprintf("Unit %s revert preview (%d target(s)): %s\nPreview only; pass --apply to revert.",
			u.ID(), len(targets), strings.Join(targets, ", "))
		out := configRenderer(cmd, f.json)
		if werr := out.WriteResult(unitRevertWire{
			SchemaVersion: unitSchemaVersion,
			Unit:          u.ID(),
			Applied:       false,
			Targets:       targets,
		}, plain); werr != nil {
			return fmt.Errorf("write agent-settings revert preview: %w", werr)
		}
		return nil
	}
	if geteuid() == 0 {
		return NewRefusal(ruleNonRootAgentSetting, agentsettings.ErrGnomeNotificationsRoot)
	}
	tx := &directStateRevertTx{provider: prov, backups: backups}
	if err := u.Revert(cmd.Context(), tx, receipt); err != nil {
		if errors.Is(err, agentsettings.ErrGnomeNotificationsRoot) ||
			errors.Is(err, agentsettings.ErrGnomeNotificationsLocked) ||
			errors.Is(err, agentsettings.ErrGnomeNotificationsDrift) {
			return NewRefusal(ruleNonRootAgentSetting, err)
		}
		return fmt.Errorf("revert agent-settings: %w", err)
	}
	plain := fmt.Sprintf("Reverted %s GNOME notification settings", u.ID())
	out := configRenderer(cmd, f.json)
	if err := out.WriteResult(unitRevertWire{
		SchemaVersion: unitSchemaVersion,
		Unit:          u.ID(),
		Reverted:      true,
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
		SchemaVersion:    unitSchemaVersion,
		Subject:          contract.UnitAgentSettings.String(),
		What:             "Configures non-root user-level GNOME desktop notification settings on Linux workstations.",
		Why:              "Suppresses noisy lock-screen and gnome-settings-daemon banners for the desktop agent account without running as root or mutating headless hosts.",
		Options:          []string{"show-in-lock-screen=false", "gnome-settings-daemon enable=false"},
		Default:          json.RawMessage(`{"show-in-lock-screen":false,"gnome-settings-daemon-enable":false}`),
		Risk:             string(contract.RiskLow),
		Undo:             "Run wskit agent-settings revert --apply to restore the recorded prior values or GNOME default true.",
		ManualEquivalent: "gsettings set org.gnome.desktop.notifications show-in-lock-screen false && gsettings set org.gnome.desktop.notifications.application:/org/gnome/desktop/notifications/application/gnome-settings-daemon/ enable false",
		Sources: []contract.ExplainSource{
			{
				URL:          "https://docs.gtk.org/gio/class.Settings.html",
				Purpose:      "GSettings schema and key behaviour on GNOME desktops",
				LastVerified: "2026-12-20",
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
