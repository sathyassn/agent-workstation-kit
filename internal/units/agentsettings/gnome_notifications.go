package agentsettings

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// Sentinel errors returned by GnomeNotificationsUnit.
var (
	// ErrGnomeNotificationsConfig reports invalid unit options or plans.
	ErrGnomeNotificationsConfig = errors.New("invalid GNOME notifications configuration")
	// ErrGnomeNotificationsDrift reports live GSettings values that changed
	// after Preview/Plan was generated.
	ErrGnomeNotificationsDrift = errors.New("GNOME notification settings changed since preview")
	// ErrGnomeNotificationsRoot reports an attempt to apply or revert user-level
	// GNOME notification settings as root (UID 0).
	ErrGnomeNotificationsRoot = errors.New("GNOME notification settings must run as a non-root desktop user")
	// ErrGnomeNotificationsLocked reports a planned GNOME notification key that
	// is policy-locked (not writable) before mutation starts.
	ErrGnomeNotificationsLocked = errors.New("GNOME notification setting is not writable")
)

// Check names reported by GnomeNotificationsUnit.Verify.
const (
	CheckGnomeNotificationsSkip               contract.CheckName = "agentsettings.gnome_notifications.skip"
	CheckGnomeNotificationsShowInLockScreen   contract.CheckName = "agentsettings.gnome_notifications.show_in_lock_screen"
	CheckGnomeNotificationsSettingsDaemon     contract.CheckName = "agentsettings.gnome_notifications.gnome_settings_daemon_enable"
	gnomeNotificationsLinuxOS                                    = "linux"
	gnomeNotificationsValueFalse                                 = "false"
	gnomeNotificationsValueTrue                                  = "true"
	gnomeNotificationsNonLinuxReason                             = "GNOME desktop notification settings apply only on Linux workstations"
	gnomeNotificationsDefaultPlanPrefix                          = "gnome-notifications-"
	gnomeNotificationsProviderTargetSeparator                    = ":"
)

// NotificationProvider is the state provider surface required by
// GnomeNotificationsUnit. *linux.GSettingsProvider satisfies it.
type NotificationProvider interface {
	contract.StateProvider
	Available(ctx context.Context) (bool, string, error)
	Writable(ctx context.Context, key contract.StateKey) (bool, error)
}

// NotificationBackupReader is the optional backup-lookup capability supplied
// by a revert transaction or test fake.
type NotificationBackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// NotificationSettingStatus records the observed vs desired state of one
// managed GNOME desktop notification key.
type NotificationSettingStatus struct {
	Key          contract.StateKey
	Schema       string
	GSettingsKey string
	Current      string
	Desired      string
	Drifted      bool
}

// NotificationCheckReport summarises a read-only Check of GNOME desktop
// notification settings.
type NotificationCheckReport struct {
	Applicable bool
	SkipReason string
	InSync     bool
	Settings   []NotificationSettingStatus
	Drift      []string
}

// GnomeNotificationsOptions configures a GnomeNotificationsUnit.
type GnomeNotificationsOptions struct {
	// OS overrides runtime.GOOS for cross-OS testing; empty uses runtime.GOOS.
	OS string
	// Provider is the Linux GSettings state provider; nil uses
	// linux.NewGSettingsProvider().
	Provider NotificationProvider
	// Geteuid reports the effective UID; nil uses os.Geteuid.
	Geteuid func() int
}

type managedGSettingsEntry struct {
	key       contract.StateKey
	schema    string
	gsKey     string
	desired   string
	fallback  string
	checkName contract.CheckName
}

func managedGnomeNotificationEntries() []managedGSettingsEntry {
	return []managedGSettingsEntry{
		{
			key:       platform.GSettingsKeyNotificationsShowInLockScreen,
			schema:    linux.GSettingsSchemaNotifications,
			gsKey:     linux.GSettingsKeyShowInLockScreen,
			desired:   gnomeNotificationsValueFalse,
			fallback:  gnomeNotificationsValueTrue,
			checkName: CheckGnomeNotificationsShowInLockScreen,
		},
		{
			key:       platform.GSettingsKeyNotificationsSettingsDaemonEnable,
			schema:    linux.GSettingsSettingsDaemonSpec,
			gsKey:     linux.GSettingsKeyEnable,
			desired:   gnomeNotificationsValueFalse,
			fallback:  gnomeNotificationsValueTrue,
			checkName: CheckGnomeNotificationsSettingsDaemon,
		},
	}
}

// GnomeNotificationsUnit configures non-root user-level GNOME desktop
// notification settings on Linux workstations (show-in-lock-screen=false and
// gnome-settings-daemon enable=false), skipping cleanly on headless or
// non-Linux hosts.
type GnomeNotificationsUnit struct {
	osName   string
	provider NotificationProvider
	geteuid  func() int
}

var _ contract.Unit = (*GnomeNotificationsUnit)(nil)

// NewGnomeNotifications constructs a GnomeNotificationsUnit without mutating
// host state.
func NewGnomeNotifications(opts GnomeNotificationsOptions) (*GnomeNotificationsUnit, error) {
	osName := opts.OS
	if osName == "" {
		osName = runtime.GOOS
	}
	prov := opts.Provider
	if prov == nil {
		prov = linux.NewGSettingsProvider()
	}
	geteuid := opts.Geteuid
	if geteuid == nil {
		geteuid = os.Geteuid
	}
	return &GnomeNotificationsUnit{
		osName:   osName,
		provider: prov,
		geteuid:  geteuid,
	}, nil
}

// ID returns contract.UnitAgentSettings.
func (*GnomeNotificationsUnit) ID() contract.UnitID { return contract.UnitAgentSettings }

// Describe declares the non-root user scope, owned GSettings state keys, and
// desktop session environment variables. Without a GNOME desktop it declares no key,
// because the engine reads every declared key before the first change.
func (u *GnomeNotificationsUnit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe gnome notifications: %w", err)
	}
	keys := []contract.StateKey{}
	avail, _, err := u.available(ctx)
	if err != nil {
		return contract.Description{}, fmt.Errorf("describe gnome notifications: %w", err)
	}
	if avail {
		for _, entry := range managedGnomeNotificationEntries() {
			keys = append(keys, entry.key)
		}
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeUser,
		DependsOn:      []contract.UnitID{},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{},
		OwnedStateKeys: keys,
		Irreversible:   []string{},
		DeclaredEnv:    []string{"HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"},
	}, nil
}

// available reports whether this machine has the settings, and if not, why.
func (u *GnomeNotificationsUnit) available(ctx context.Context) (bool, string, error) {
	if u.osName != gnomeNotificationsLinuxOS {
		return false, gnomeNotificationsNonLinuxReason, nil
	}
	return u.provider.Available(ctx) //nolint:wrapcheck // the callers say what they did
}

// Check inspects the current GNOME notification settings read-only and reports
// any drift from the desired values. On non-Linux or headless hosts without
// GNOME/gsettings, Applicable is false and InSync is true.
func (u *GnomeNotificationsUnit) Check(ctx context.Context) (NotificationCheckReport, error) {
	if err := ctx.Err(); err != nil {
		return NotificationCheckReport{}, fmt.Errorf("check gnome notifications: %w", err)
	}
	avail, reason, err := u.available(ctx)
	if err != nil {
		return NotificationCheckReport{}, fmt.Errorf("check gnome notifications: %w", err)
	}
	if !avail {
		return NotificationCheckReport{
			Applicable: false,
			SkipReason: reason,
			InSync:     true,
		}, nil
	}

	entries := managedGnomeNotificationEntries()
	settings := make([]NotificationSettingStatus, 0, len(entries))
	var drift []string
	for _, entry := range entries {
		cur, err := u.provider.Read(ctx, entry.key)
		if err != nil {
			return NotificationCheckReport{}, fmt.Errorf("check %s: %w", entry.key, err)
		}
		drifted := cur.Value != entry.desired
		settings = append(settings, NotificationSettingStatus{
			Key:          entry.key,
			Schema:       entry.schema,
			GSettingsKey: entry.gsKey,
			Current:      cur.Value,
			Desired:      entry.desired,
			Drifted:      drifted,
		})
		if drifted {
			drift = append(drift, fmt.Sprintf("%s=%s (want %s)", entry.key, cur.Value, entry.desired))
		}
	}
	return NotificationCheckReport{
		Applicable: true,
		InSync:     len(drift) == 0,
		Settings:   settings,
		Drift:      drift,
	}, nil
}

// Preview computes the side-effect-free plan for GNOME notification settings.
// It is an explicit alias for Plan.
func (u *GnomeNotificationsUnit) Preview(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	return u.Plan(ctx, in)
}

// Plan inspects live GNOME notification state without making any changes and
// produces a deterministic, digest-bound plan.
func (u *GnomeNotificationsUnit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan gnome notifications: %w", err)
	}
	if in.Platform.OS != "" && in.Platform.OS != u.osName {
		return contract.Plan{}, fmt.Errorf("%w: plan platform %q differs from unit platform %q",
			ErrGnomeNotificationsConfig, in.Platform.OS, u.osName)
	}

	rep, err := u.Check(ctx)
	if err != nil {
		return contract.Plan{}, err
	}
	if !rep.Applicable {
		outcome := contract.OutcomeSkipped
		id, dig := computeGnomePlanID("skip", rep.SkipReason, nil)
		return contract.Plan{
			ID:          id,
			Unit:        u.ID(),
			Digest:      dig,
			Changes:     []contract.Change{},
			NonDefaults: []contract.ConfigKey{},
			BlockedBy:   []string{rep.SkipReason},
			CannotUndo:  []string{},
			Outcome:     &outcome,
		}, nil
	}

	changes := make([]contract.Change, 0, len(rep.Settings))
	for _, st := range rep.Settings {
		action := contract.ActionNone
		if st.Drifted {
			action = contract.ActionSet
		}
		changes = append(changes, contract.Change{
			Target: u.stateTarget(st.Key),
			Action: action,
			Before: stateDigest(st.Current),
			After:  stateDigest(st.Desired),
			Risk:   contract.RiskLow,
		})
	}
	id, dig := computeGnomePlanID("apply", "", changes)
	return contract.Plan{
		ID:          id,
		Unit:        u.ID(),
		Digest:      dig,
		Changes:     changes,
		NonDefaults: []contract.ConfigKey{},
		BlockedBy:   []string{},
		CannotUndo:  []string{},
	}, nil
}

// Apply idempotently sets any drifted GNOME notification keys through
// tx.SetState after checking non-root execution and pre-apply drift.
func (u *GnomeNotificationsUnit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply gnome notifications: %w", err)
	}
	if p.Unit != u.ID() {
		return fmt.Errorf("%w: %w: plan belongs to unit %q", contract.ErrApplyPreflight, ErrGnomeNotificationsConfig, p.Unit)
	}
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped && len(p.Changes) == 0 {
		return nil
	}
	if u.geteuid() == 0 {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, ErrGnomeNotificationsRoot)
	}

	rep, err := u.Check(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	if !rep.Applicable {
		return fmt.Errorf("%w: %w: GNOME notification support disappeared since preview (%s)",
			contract.ErrApplyPreflight, ErrGnomeNotificationsDrift, rep.SkipReason)
	}
	if len(p.Changes) != len(rep.Settings) {
		return fmt.Errorf("%w: %w: preview has %d changes, expected %d",
			contract.ErrApplyPreflight, ErrGnomeNotificationsDrift, len(p.Changes), len(rep.Settings))
	}

	// Verify live state matches every planned Before digest before mutating.
	for i, st := range rep.Settings {
		ch := p.Changes[i]
		if ch.Target != u.stateTarget(st.Key) {
			return fmt.Errorf("%w: %w: unexpected target %q",
				contract.ErrApplyPreflight, ErrGnomeNotificationsConfig, ch.Target)
		}
		if stateDigest(st.Current) != ch.Before {
			return fmt.Errorf("%w: %w: %s changed from previewed state",
				contract.ErrApplyPreflight, ErrGnomeNotificationsDrift, st.Key)
		}
	}

	// Verify writability of every planned mutation before changing any key.
	for i, st := range rep.Settings {
		if p.Changes[i].Action != contract.ActionSet {
			continue
		}
		writable, err := u.provider.Writable(ctx, st.Key)
		if err != nil {
			return fmt.Errorf("%w: check writability of %s: %w", contract.ErrApplyPreflight, st.Key, err)
		}
		if !writable {
			return fmt.Errorf("%w: %w: %s", contract.ErrApplyPreflight, ErrGnomeNotificationsLocked, st.Key)
		}
	}

	for i, st := range rep.Settings {
		if p.Changes[i].Action != contract.ActionSet {
			continue
		}
		if err := tx.SetState(ctx, u.provider, st.Key, contract.State{Value: st.Desired}); err != nil {
			return fmt.Errorf("apply %s: %w", st.Key, err)
		}
	}
	return nil
}

// Verify reads live GNOME notification settings and confirms every managed key
// matches its desired value.
func (u *GnomeNotificationsUnit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify gnome notifications: %w", err)
	}
	if p.Unit != u.ID() {
		return contract.Result{}, fmt.Errorf("%w: plan belongs to unit %q", ErrGnomeNotificationsConfig, p.Unit)
	}
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped && len(p.Changes) == 0 {
		reason := gnomeNotificationsNonLinuxReason
		if len(p.BlockedBy) > 0 {
			reason = p.BlockedBy[0]
		}
		return contract.Result{
			Unit:    u.ID(),
			Outcome: contract.OutcomeSkipped,
			Checks: []contract.CheckResult{
				{Name: CheckGnomeNotificationsSkip, OK: true, Detail: reason},
			},
		}, nil
	}

	rep, err := u.Check(ctx)
	if err != nil {
		return contract.Result{}, err
	}
	if !rep.Applicable {
		return contract.Result{
			Unit:    u.ID(),
			Outcome: contract.OutcomeFailed,
			Checks: []contract.CheckResult{
				{Name: CheckGnomeNotificationsSkip, OK: false, Detail: rep.SkipReason},
			},
		}, nil
	}

	entries := managedGnomeNotificationEntries()
	checks := make([]contract.CheckResult, 0, len(rep.Settings))
	outcome := contract.OutcomeVerified
	for i, st := range rep.Settings {
		ok := !st.Drifted
		detail := fmt.Sprintf("%s=%s", st.Key, st.Current)
		if !ok {
			detail = fmt.Sprintf("%s=%s (want %s)", st.Key, st.Current, st.Desired)
			outcome = contract.OutcomeStale
		}
		checks = append(checks, contract.CheckResult{
			Name:   entries[i].checkName,
			OK:     ok,
			Detail: detail,
		})
	}
	return contract.Result{
		Unit:    u.ID(),
		Outcome: outcome,
		Checks:  checks,
	}, nil
}

// Revert restores each GNOME notification key modified in r back to its prior
// recorded value (from the transaction backup snapshot or receipt before
// digest, falling back to GNOME's default "true" when neither is recorded).
func (u *GnomeNotificationsUnit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert gnome notifications: %w", err)
	}
	if r.Unit != u.ID() {
		return fmt.Errorf("%w: %w: receipt belongs to unit %q", contract.ErrApplyPreflight, ErrGnomeNotificationsConfig, r.Unit)
	}
	if len(r.Changes) == 0 {
		return nil
	}
	if u.geteuid() == 0 {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, ErrGnomeNotificationsRoot)
	}
	rep, err := u.Check(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	if !rep.Applicable {
		return fmt.Errorf("%w: %w: cannot revert when GNOME notification support is unavailable (%s)",
			contract.ErrApplyPreflight, ErrGnomeNotificationsDrift, rep.SkipReason)
	}

	reader, _ := tx.(NotificationBackupReader)
	type revertOp struct {
		key  contract.StateKey
		want string
	}
	ops := make([]revertOp, 0, len(r.Changes))
	for _, ch := range slices.Backward(r.Changes) {
		if ch.Action == contract.ActionNone {
			continue
		}
		entry, ok := u.entryForTarget(ch.Target)
		if !ok {
			return fmt.Errorf("%w: %w: unknown revert target %q", contract.ErrApplyPreflight, ErrGnomeNotificationsConfig, ch.Target)
		}
		prior, err := resolvePriorBool(entry, ch, reader)
		if err != nil {
			return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
		}
		ops = append(ops, revertOp{key: entry.key, want: prior})
	}

	pending := make([]revertOp, 0, len(ops))
	for _, op := range ops {
		cur, err := u.provider.Read(ctx, op.key)
		if err != nil {
			return fmt.Errorf("%w: revert read %s: %w", contract.ErrApplyPreflight, op.key, err)
		}
		if cur.Value == op.want {
			continue
		}
		writable, err := u.provider.Writable(ctx, op.key)
		if err != nil {
			return fmt.Errorf("%w: revert check writability of %s: %w", contract.ErrApplyPreflight, op.key, err)
		}
		if !writable {
			return fmt.Errorf("%w: %w: %s", contract.ErrApplyPreflight, ErrGnomeNotificationsLocked, op.key)
		}
		pending = append(pending, op)
	}

	for _, op := range pending {
		if err := tx.SetState(ctx, u.provider, op.key, contract.State{Value: op.want}); err != nil {
			return fmt.Errorf("revert %s: %w", op.key, err)
		}
	}
	return nil
}

// Status reports whether GNOME notification settings are applied and any
// detected drift.
func (u *GnomeNotificationsUnit) Status(ctx context.Context) (contract.Status, error) {
	rep, err := u.Check(ctx)
	if err != nil {
		return contract.Status{}, err
	}
	drift := rep.Drift
	if drift == nil {
		drift = []string{}
	}
	return contract.Status{
		Unit:    u.ID(),
		Applied: rep.Applicable && rep.InSync,
		Drift:   drift,
	}, nil
}

// StatusWithReceipt reports drift only once the kit has applied the settings:
// before the first apply, or after a revert, a different value is the
// person's own.
func (u *GnomeNotificationsUnit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	st, err := u.Status(ctx)
	if err != nil {
		return contract.Status{}, err
	}
	if last == nil {
		st.Drift = []string{}
	}
	return st, nil
}

func (u *GnomeNotificationsUnit) stateTarget(key contract.StateKey) string {
	return string(u.provider.Name()) + gnomeNotificationsProviderTargetSeparator + string(key)
}

func (u *GnomeNotificationsUnit) entryForTarget(target string) (managedGSettingsEntry, bool) {
	prefix := string(u.provider.Name()) + gnomeNotificationsProviderTargetSeparator
	keyStr := strings.TrimPrefix(target, prefix)
	for _, entry := range managedGnomeNotificationEntries() {
		if string(entry.key) == keyStr {
			return entry, true
		}
	}
	return managedGSettingsEntry{}, false
}

func resolvePriorBool(entry managedGSettingsEntry, ch contract.AppliedChange, reader NotificationBackupReader) (string, error) {
	if reader != nil && ch.Backup != "" {
		if data, ok := reader.Backup(ch.Backup); ok {
			vals, err := linux.DecodeGSettingsSnapshot(data)
			if err != nil {
				return "", fmt.Errorf("revert backup %q: %w", ch.Backup, err)
			}
			val, exists := vals[entry.key]
			if !exists {
				return "", fmt.Errorf("%w: backup %q lacks key %q", ErrGnomeNotificationsConfig, ch.Backup, entry.key)
			}
			if ch.Before != "" && stateDigest(val) != ch.Before {
				return "", fmt.Errorf("%w: backup %q for %s does not match receipt before digest",
					ErrGnomeNotificationsDrift, ch.Backup, entry.key)
			}
			return val, nil
		}
	}
	switch ch.Before {
	case "":
		return entry.fallback, nil
	case stateDigest(gnomeNotificationsValueTrue):
		return gnomeNotificationsValueTrue, nil
	case stateDigest(gnomeNotificationsValueFalse):
		return gnomeNotificationsValueFalse, nil
	default:
		return "", fmt.Errorf("%w: cannot decode prior boolean value for %s", ErrGnomeNotificationsDrift, entry.key)
	}
}

func stateDigest(val string) contract.Digest {
	sum := sha256.Sum256([]byte(val))
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func computeGnomePlanID(mode, reason string, changes []contract.Change) (contract.PlanID, contract.Digest) {
	h := sha256.New()
	_, _ = h.Write([]byte(mode + "\x00" + reason + "\x00"))
	for _, ch := range changes {
		_, _ = h.Write([]byte(ch.Target + "\x00" + string(ch.Action) + "\x00" + string(ch.Before) + "\x00" + string(ch.After) + "\x00"))
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return contract.PlanID(gnomeNotificationsDefaultPlanPrefix + sum[:16]), contract.Digest(sum)
}
