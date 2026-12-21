package cli

import (
	"bytes"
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
	agentSettingsJournalSub  = "agent-settings"
	journalDirName           = "journal"
	hostLockFileName         = "host.lock"
	// sourcesCheckedOn20261220 is the LastVerified date of explain sources
	// that were last checked on 20 December 2026.
	sourcesCheckedOn20261220 = "2026-12-20"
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
	if err := eng.RecordAccountBaseline(cmd.Context(), u); err != nil {
		return rootStepError(err)
	}
	if err := eng.Apply(cmd.Context(), u, p); err != nil {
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
	journalDir := filepath.Join(stateDir, journalDirName, agentSettingsJournalSub)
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
		return nil
	}
	if geteuid() == 0 {
		return NewRefusal(ruleNonRootAgentSetting, agentsettings.ErrGnomeNotificationsRoot)
	}
	eng, err := newAgentSettingsEngine(opts, prov)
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
				LastVerified: sourcesCheckedOn20261220,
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
