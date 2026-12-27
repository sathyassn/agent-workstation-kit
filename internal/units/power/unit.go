package power

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	// KeyAlwaysOn carries the preset setting always_on_services into the
	// unit: "true" or "false". A missing value is "false".
	KeyAlwaysOn contract.ConfigKey = "power.always_on_services"

	// OSMacOS is the platform name of macOS in contract.PlatformFacts.
	OSMacOS = "macos"

	// DefaultStateDir holds the record of the earlier values. It uses the
	// canonical /private/var, because /var is a link on macOS.
	DefaultStateDir = "/private/var/db/agent-workstation-kit/power"
	// RecordFilename is the record that undo reads.
	RecordFilename = "earlier-values.json"

	// CheckRecord is the check that the earlier values are recorded.
	CheckRecord = "power.earlier_values"

	targetPrefix = string(contract.ProviderPower) + ":"
)

// Sentinel errors of the power unit.
var (
	ErrInvalidConfig = errors.New("power: invalid configuration")
	// ErrPlanDrifted reports that the Mac no longer fits the approved plan.
	ErrPlanDrifted = errors.New("power: the Mac changed since the preview")
	// ErrChangedByOthers reports a value that undo must not replace.
	ErrChangedByOthers = errors.New("power: somebody changed a power setting after the kit; undo changes nothing")
	// ErrNothingToUndo reports that the kit changed no power setting here.
	ErrNothingToUndo = errors.New("power: the kit has not changed a power setting on this Mac")
	// ErrRecordInvalid reports a record of earlier values that cannot be used.
	ErrRecordInvalid = errors.New("power: the record of the earlier values is not valid")
	// ErrNeedsAdministrator reports a file that only an administrator reads.
	ErrNeedsAdministrator = errors.New("power: only an administrator can read the record of the earlier values")
	errNoFileTx           = errors.New("power: the transaction cannot replace files")
)

// Provider reads and writes the power settings of the Mac.
type Provider interface {
	contract.StateProvider
	Settings(ctx context.Context) (darwin.PowerSettings, error)
}

// Options configure a Unit. The zero value is the real Mac.
type Options struct {
	// Provider is the power provider; nil uses pmset.
	Provider Provider
	// Runner runs the read-only commands of Comeback; nil runs them for real.
	Runner platform.CommandRunner
	// StateDir is the folder of the record; empty is DefaultStateDir.
	StateDir string
	// Root is a test root in front of StateDir when the unit reads.
	Root string
}

// Unit implements contract.Unit and engine.RootRevertUnit for
// contract.UnitPower. An approved run needs nothing from an earlier call, so the
// preview and the run can be two processes.
type Unit struct {
	opts     Options
	provider Provider

	mu sync.Mutex
	// planned is what the unit found when it made a plan, for the text beside it.
	planned map[contract.PlanID]Planned
}

// Planned is what the unit found when it made a plan.
type Planned struct {
	Assessment Assessment // of an apply
	Undo       []UndoStep // of an undo
}

// Planned returns what a plan of this process was made from. A second look at the
// Mac could find other values than the ones that the plan has.
func (u *Unit) Planned(id contract.PlanID) (Planned, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	p, ok := u.planned[id]
	return p, ok
}

func (u *Unit) keep(id contract.PlanID, p Planned) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.planned == nil {
		u.planned = map[contract.PlanID]Planned{}
	}
	u.planned[id] = p
}

var _ contract.Unit = (*Unit)(nil)

// New returns a power Unit.
func New(opts Options) *Unit {
	p := opts.Provider
	if p == nil {
		p = &darwin.PowerProvider{Runner: platform.OSCommandRunner{}}
	}
	return &Unit{opts: opts, provider: p}
}

// Provider returns the provider that the engine must register.
func (u *Unit) Provider() contract.StateProvider { return u.provider }

// RecordPath returns the path of the record of the earlier values.
func (u *Unit) RecordPath() string {
	dir := u.opts.StateDir
	if dir == "" {
		dir = DefaultStateDir
	}
	return path.Join(dir, RecordFilename)
}

// managedSetting is a power setting the unit owns.
type managedSetting struct {
	key    contract.StateKey
	label  string
	wanted string
}

func managedSettings() []managedSetting {
	return []managedSetting{
		{platform.PowerKeyACSleep, "sleep on wall power, in minutes (0 is never)", platform.PowerValueNeverSleep},
		{platform.PowerKeyACAutoRestart, "start after a power failure (1 is on)", platform.PowerValueStartAfterFailure},
	}
}

// SettingState is one setting as the unit found it.
type SettingState struct {
	Key    contract.StateKey `json:"key"`
	Label  string            `json:"label"`
	Known  bool              `json:"known"`
	Value  string            `json:"value,omitempty"`
	Wanted string            `json:"wanted"`
	// Change is true when the unit would write Wanted.
	Change bool `json:"change"`
}

// Assessment is what the unit found and would do.
type Assessment struct {
	// Skip is the reason why the unit does nothing here; empty means it acts.
	Skip     string         `json:"skip,omitempty"`
	Settings []SettingState `json:"settings"`
	// Notes name everything that stays as it is and that a person must know.
	Notes []string `json:"notes"`
}

// ID returns contract.UnitPower.
func (u *Unit) ID() contract.UnitID { return contract.UnitPower }

// Describe returns the static description of the unit.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	keys := make([]contract.StateKey, 0, len(managedSettings()))
	for _, s := range managedSettings() {
		keys = append(keys, s.key)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitBaseline},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.RecordPath()},
		OwnedStateKeys: keys,
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

func skipped(reason string) Assessment {
	return Assessment{Skip: reason, Settings: []SettingState{}, Notes: []string{}}
}

// Assess decides whether the unit acts on this Mac and reads the settings.
// It changes nothing.
func (u *Unit) Assess(ctx context.Context, in contract.Inputs) (Assessment, error) {
	if err := ctx.Err(); err != nil {
		return Assessment{}, fmt.Errorf("assess %s: %w", u.ID(), err)
	}
	if in.Platform.OS != OSMacOS {
		return skipped("the power unit is only for macOS"), nil
	}
	alwaysOn := false
	if raw := strings.TrimSpace(in.Config[KeyAlwaysOn]); raw != "" {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			return Assessment{}, fmt.Errorf("%w: %s must be true or false", ErrInvalidConfig, KeyAlwaysOn)
		}
		alwaysOn = value
	}
	if !alwaysOn {
		return skipped("the setting always_on_services is off, so this Mac may sleep"), nil
	}
	switch in.FormFactor {
	case contract.FormFactorFixed:
	case contract.FormFactorPortable:
		return skipped(skipPortable), nil
	default:
		return skipped("it is not known whether this Mac is portable, so its power settings stay as they are"), nil
	}
	live, err := u.provider.Settings(ctx)
	if err != nil {
		return Assessment{}, fmt.Errorf("assess %s: %w", u.ID(), err)
	}
	if live.Battery {
		return skipped(skipPortable), nil
	}

	out := Assessment{Settings: []SettingState{}, Notes: []string{}}
	anyKnown := false
	for _, s := range managedSettings() {
		v := live.Get(s.key)
		out.Settings = append(out.Settings, SettingState{
			Key: s.key, Label: s.label, Known: v.Known, Value: v.Value, Wanted: s.wanted,
			Change: v.Known && v.Value != s.wanted,
		})
		if v.Known {
			anyKnown = true
			continue
		}
		out.Notes = append(out.Notes, "This Mac does not report the setting \""+s.label+"\". The kit does not change it; a person looks in System Settings, Energy.")
	}
	if !anyKnown {
		return skipped("this Mac reports none of the power settings the kit manages"), nil
	}
	if live.UPS {
		out.Notes = append(out.Notes, "This Mac has separate settings for a UPS. The kit leaves them as they are.")
	}
	return out, nil
}

const skipPortable = "this Mac is portable; the kit changes power settings only on a Mac that stands in one place"

// prepared is a plan together with the record it writes.
type prepared struct {
	plan         contract.Plan
	assessment   Assessment
	recordBefore []byte
	recordAfter  []byte
}

func (u *Unit) prepare(ctx context.Context, in contract.Inputs) (prepared, error) {
	a, err := u.Assess(ctx, in)
	if err != nil {
		return prepared{}, err
	}
	plan := contract.Plan{
		Unit: u.ID(), Changes: []contract.Change{}, NonDefaults: []contract.ConfigKey{},
		BlockedBy: []string{}, CannotUndo: []string{},
	}
	if a.Skip != "" {
		outcome := contract.OutcomeSkipped
		plan.Outcome = &outcome
		plan.BlockedBy = []string{a.Skip}
		plan.ID = planID("skip", nil, []string{a.Skip})
		plan.Digest = digestBytes([]byte(plan.ID))
		return prepared{plan: plan, assessment: a}, nil
	}

	before, raw, err := u.readRecord()
	if err != nil {
		return prepared{}, err
	}
	after := before
	for _, s := range a.Settings {
		if s.Change {
			after = after.with(s.Key, earlierValue{Earlier: s.Value, Set: s.Wanted})
		}
	}
	next := raw
	if len(after.Values) > 0 {
		if next, err = encodeRecord(after); err != nil {
			return prepared{}, err
		}
	}
	if next != nil {
		plan.Changes = append(plan.Changes, recordChange(u.RecordPath(), raw, next))
	}
	for _, s := range a.Settings {
		if !s.Known {
			continue
		}
		action := contract.ActionNone
		if s.Change {
			action = contract.ActionSet
		}
		plan.Changes = append(plan.Changes, contract.Change{
			Target: targetPrefix + string(s.Key), Action: action,
			Before: digestBytes([]byte(s.Value)), After: digestBytes([]byte(s.Wanted)),
			Risk: contract.RiskMedium,
		})
	}
	plan.ID = planID("apply", plan.Changes, a.Notes)
	plan.Digest = digestBytes([]byte(plan.ID))
	return prepared{plan: plan, assessment: a, recordBefore: raw, recordAfter: next}, nil
}

func recordChange(target string, before, after []byte) contract.Change {
	ch := contract.Change{Target: target, Action: contract.ActionNone, After: digestBytes(after), Risk: contract.RiskLow}
	if before == nil {
		ch.Action = contract.ActionCreate
		return ch
	}
	ch.Before = digestBytes(before)
	if !bytes.Equal(before, after) {
		ch.Action = contract.ActionReplace
	}
	return ch
}

// Plan reads the Mac and returns the changes the unit would make.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	p, err := u.prepare(ctx, in)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	u.keep(p.plan.ID, Planned{Assessment: p.assessment})
	return p.plan, nil
}

// again prepares the plan from the staged inputs once more and compares it
// with the approved one, so a change by somebody else stops the run.
func (u *Unit) again(ctx context.Context, p contract.Plan) (prepared, error) {
	if p.Unit != u.ID() || p.StagedInputs == nil {
		return prepared{}, fmt.Errorf("%w: the plan has no staged inputs", ErrPlanDrifted)
	}
	now, err := u.prepare(ctx, *p.StagedInputs)
	if err != nil {
		return prepared{}, err
	}
	if now.plan.ID != p.ID || !slices.Equal(now.plan.Changes, p.Changes) {
		return prepared{}, ErrPlanDrifted
	}
	return now, nil
}

// CheckPreconditions reads the Mac again under the engine's locks.
func (u *Unit) CheckPreconditions(ctx context.Context, p contract.Plan) error {
	if _, err := u.again(ctx, p); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	return nil
}

// Apply records the earlier values and then sets the new ones.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	now, err := u.again(ctx, p)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if now.assessment.Skip != "" {
		return nil
	}
	for _, note := range now.assessment.Notes {
		tx.Emit(contract.Event{Unit: u.ID(), Kind: contract.EventWarning, Text: note})
	}
	if !bytes.Equal(now.recordBefore, now.recordAfter) {
		if err := u.replaceRecord(ctx, tx, now.recordBefore, now.recordAfter); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}
	for _, s := range now.assessment.Settings {
		if !s.Change {
			continue
		}
		if err := tx.SetState(ctx, u.provider, s.Key, contract.State{Value: s.Wanted}); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}
	return nil
}

func (u *Unit) replaceRecord(ctx context.Context, tx contract.Tx, before, after []byte) error {
	files, ok := tx.(contract.FileTx)
	if !ok {
		return errNoFileTx
	}
	var beforeDigest contract.Digest
	if before != nil {
		beforeDigest = digestBytes(before)
	}
	if err := files.ReplaceFile(ctx, u.RecordPath(), beforeDigest, after); err != nil {
		return fmt.Errorf("write the record of the earlier values: %w", err)
	}
	return nil
}

// Verify reads the Mac again and checks every setting of the plan.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped {
		return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeSkipped, Checks: []contract.CheckResult{}}, nil
	}
	res, err := u.checkSettings(ctx)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	for _, ch := range p.Changes {
		if ch.Target != u.RecordPath() {
			continue
		}
		_, raw, err := u.readRecord()
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		check := contract.CheckResult{Name: CheckRecord, OK: raw != nil && digestBytes(raw) == ch.After, Detail: "the earlier values are recorded"}
		if !check.OK {
			check.Detail = "the record of the earlier values is missing or different"
			res.Outcome = contract.OutcomeFailed
		}
		res.Checks = append(res.Checks, check)
	}
	return res, nil
}

// VerifyCurrent checks the settings without a plan. It needs no administrator
// rights and changes nothing.
func (u *Unit) VerifyCurrent(ctx context.Context, in contract.Inputs) (contract.Result, string, error) {
	a, err := u.Assess(ctx, in)
	if err != nil {
		return contract.Result{}, "", err
	}
	if a.Skip != "" {
		return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeSkipped, Checks: []contract.CheckResult{}}, a.Skip, nil
	}
	res, err := u.checkSettings(ctx)
	if err != nil {
		return contract.Result{}, "", fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	return res, "", nil
}

func (u *Unit) checkSettings(ctx context.Context) (contract.Result, error) {
	live, err := u.provider.Settings(ctx)
	if err != nil {
		return contract.Result{}, fmt.Errorf("read power settings: %w", err)
	}
	res := contract.Result{Unit: u.ID(), Outcome: contract.OutcomeVerified, Checks: []contract.CheckResult{}}
	for _, s := range managedSettings() {
		v := live.Get(s.key)
		check := contract.CheckResult{Name: contract.CheckName(s.key), OK: true, Detail: s.label + ": " + v.Value}
		switch {
		case !v.Known:
			check.Detail = s.label + ": this Mac does not report the setting, and the kit did not change it"
		case v.Value != s.wanted:
			check.OK = false
			check.Detail = s.label + ": " + v.Value + ", wanted " + s.wanted
			res.Outcome = contract.OutcomeFailed
		}
		res.Checks = append(res.Checks, check)
	}
	return res, nil
}

// Status reports whether the kit changed power settings here and which of
// them somebody changed since.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	st := contract.Status{Unit: u.ID(), Drift: []string{}}
	r, raw, err := u.readRecord()
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if raw == nil {
		return st, nil
	}
	st.Applied = true
	live, err := u.provider.Settings(ctx)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	for _, s := range managedSettings() {
		rec, ours := r.Values[s.key]
		if !ours {
			continue
		}
		v := live.Get(s.key)
		switch {
		case !v.Known:
			st.Drift = append(st.Drift, string(s.key)+": this Mac no longer reports the setting")
		case v.Value != rec.Set:
			st.Drift = append(st.Drift, string(s.key)+": is "+v.Value+", the kit set "+rec.Set)
		}
	}
	return st, nil
}

// UndoStep is one setting in an undo.
type UndoStep struct {
	Key     contract.StateKey `json:"key"`
	Label   string            `json:"label"`
	Current string            `json:"current"`
	Earlier string            `json:"earlier"`
	// Done is true when the setting already has its earlier value.
	Done bool `json:"done"`
}

// undoSteps compares the Mac with r. It refuses as a whole when one setting
// has a value that neither the kit nor the earlier state explains.
func (u *Unit) undoSteps(ctx context.Context, r record) ([]UndoStep, error) {
	live, err := u.provider.Settings(ctx)
	if err != nil {
		return nil, fmt.Errorf("read power settings: %w", err)
	}
	steps := []UndoStep{}
	var problems []string
	for _, s := range managedSettings() {
		rec, ours := r.Values[s.key]
		if !ours {
			continue
		}
		v := live.Get(s.key)
		switch {
		case !v.Known:
			problems = append(problems, string(s.key)+" is no longer reported by this Mac")
		case v.Value != rec.Earlier && v.Value != rec.Set:
			command, cmdErr := darwin.PowerCommand(s.key, rec.Set)
			if cmdErr != nil {
				return nil, fmt.Errorf("%w: %w", ErrRecordInvalid, cmdErr)
			}
			problems = append(problems, fmt.Sprintf("%s is %s, the kit set %s and it was %s before; to undo anyway, a person first runs: %s",
				s.key, v.Value, rec.Set, rec.Earlier, command))
		}
		steps = append(steps, UndoStep{Key: s.key, Label: s.label, Current: v.Value, Earlier: rec.Earlier, Done: v.Value == rec.Earlier})
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrChangedByOthers, strings.Join(problems, "; "))
	}
	return steps, nil
}

// PreviewUndo returns what undo would put back.
func (u *Unit) PreviewUndo(ctx context.Context) ([]UndoStep, error) {
	r, raw, err := u.readRecord()
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, ErrNothingToUndo
	}
	return u.undoSteps(ctx, r)
}

// PlanRevert returns the undo as a plan, bound to the bytes of the record.
func (u *Unit) PlanRevert(ctx context.Context, r contract.Receipt) (contract.Plan, map[string][]byte, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, nil, fmt.Errorf("plan undo %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() {
		return contract.Plan{}, nil, fmt.Errorf("plan undo %s: %w: the receipt is for %q", u.ID(), ErrInvalidConfig, r.Unit)
	}
	rec, raw, err := u.readRecord()
	if err != nil {
		return contract.Plan{}, nil, fmt.Errorf("plan undo %s: %w", u.ID(), err)
	}
	if raw == nil {
		return contract.Plan{}, nil, fmt.Errorf("plan undo %s: %w", u.ID(), ErrNothingToUndo)
	}
	steps, err := u.undoSteps(ctx, rec)
	if err != nil {
		return contract.Plan{}, nil, fmt.Errorf("plan undo %s: %w", u.ID(), err)
	}
	changes := u.undoChanges(steps, raw)
	id := planID("undo", changes, nil)
	u.keep(id, Planned{Undo: steps})
	return contract.Plan{
		ID: id, Unit: u.ID(), Digest: digestBytes([]byte(id)), Changes: changes,
		NonDefaults: []contract.ConfigKey{}, BlockedBy: []string{}, CannotUndo: []string{},
	}, map[string][]byte{u.RecordPath(): raw}, nil
}

func (u *Unit) undoChanges(steps []UndoStep, raw []byte) []contract.Change {
	changes := make([]contract.Change, 0, len(steps)+1)
	for _, s := range steps {
		action := contract.ActionSet
		if s.Done {
			action = contract.ActionNone
		}
		changes = append(changes, contract.Change{
			Target: targetPrefix + string(s.Key), Action: action,
			Before: digestBytes([]byte(s.Current)), After: digestBytes([]byte(s.Earlier)),
			Risk: contract.RiskMedium,
		})
	}
	return append(changes, contract.Change{
		Target: u.RecordPath(), Action: contract.ActionRemove, Before: digestBytes(raw), Risk: contract.RiskLow,
	})
}

// CheckRevertPreconditions reads the Mac again under the engine's locks. A
// resumed undo accepts settings that an earlier attempt already put back.
func (u *Unit) CheckRevertPreconditions(ctx context.Context, p contract.Plan, r contract.Receipt, resuming bool, _ []string) error {
	if p.Unit != u.ID() || r.Unit != u.ID() || p.StagedInputs == nil {
		return fmt.Errorf("undo %s: %w", u.ID(), ErrPlanDrifted)
	}
	staged, ok := p.StagedInputs.Files[u.RecordPath()]
	if !ok {
		return fmt.Errorf("undo %s: %w: the plan has no record of the earlier values", u.ID(), ErrPlanDrifted)
	}
	rec, raw, err := u.readRecord()
	if err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	if raw == nil && resuming {
		// The record goes last, so every setting is already back.
		return nil
	}
	if !bytes.Equal(raw, staged) {
		return fmt.Errorf("undo %s: %w: the record of the earlier values is different", u.ID(), ErrPlanDrifted)
	}
	steps, err := u.undoSteps(ctx, rec)
	if err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	if !resuming && !slices.Equal(u.undoChanges(steps, raw), p.Changes) {
		return fmt.Errorf("undo %s: %w", u.ID(), ErrPlanDrifted)
	}
	return nil
}

// Revert puts the earlier values back and then removes the record. It checks
// every setting before it writes the first one.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() {
		return fmt.Errorf("undo %s: %w: the receipt is for %q", u.ID(), ErrInvalidConfig, r.Unit)
	}
	rec, raw, err := u.readRecord()
	if err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	if raw == nil {
		return nil
	}
	steps, err := u.undoSteps(ctx, rec)
	if err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	for _, s := range steps {
		if s.Done {
			continue
		}
		if err := tx.SetState(ctx, u.provider, s.Key, contract.State{Value: s.Earlier}); err != nil {
			return fmt.Errorf("undo %s: %w", u.ID(), err)
		}
	}
	if err := u.replaceRecord(ctx, tx, raw, nil); err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	return nil
}

func planID(kind string, changes []contract.Change, notes []string) contract.PlanID {
	h := sha256.New()
	_, _ = h.Write([]byte(kind))
	for _, ch := range changes {
		_, _ = h.Write([]byte("\x00" + ch.Target + "\x00" + string(ch.Action) + "\x00" + string(ch.Before) + "\x00" + string(ch.After)))
	}
	for _, note := range notes {
		_, _ = h.Write([]byte("\x01" + note))
	}
	return contract.PlanID("power-" + kind + "-" + hex.EncodeToString(h.Sum(nil))[:16])
}

func digestBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}
