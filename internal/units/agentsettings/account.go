package agentsettings

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// reasonNoProgram is why there is no settings file to write.
const reasonNoProgram = "wskit found no agent program in this account whose settings it can store (Claude Code, Codex, Grok, agy)"

// AccountUnit is everything that agent-settings sets for one account: the
// settings files of the agent programs, the stored answer to who uses the login,
// and the GNOME notification settings of a Linux desktop. All of it goes into
// one run, so one undo takes it back.
type AccountUnit struct {
	files   *Unit
	desktop *GnomeNotificationsUnit

	mu    sync.Mutex
	plans map[contract.PlanID]accountPlan
}

type accountPlan struct {
	files, desktop contract.Plan
	changes        []contract.Change
}

var _ contract.Unit = (*AccountUnit)(nil)

// NewAccountUnit joins the two parts.
func NewAccountUnit(files *Unit, desktop *GnomeNotificationsUnit) *AccountUnit {
	return &AccountUnit{files: files, desktop: desktop, plans: map[contract.PlanID]accountPlan{}}
}

// ID returns contract.UnitAgentSettings.
func (u *AccountUnit) ID() contract.UnitID { return contract.UnitAgentSettings }

// Describe joins what the two parts declare.
func (u *AccountUnit) Describe(ctx context.Context) (contract.Description, error) {
	files, err := u.files.Describe(ctx)
	if err != nil {
		return contract.Description{}, err
	}
	desc, err := u.desktop.Describe(ctx)
	if err != nil {
		return contract.Description{}, err
	}
	desc.OwnedPaths = files.OwnedPaths
	return desc, nil
}

// Plan joins the plans of the two parts. Without a GNOME desktop the plan holds
// only files. in.Config is the configuration of the files (see ParseConfig).
func (u *AccountUnit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	desktop, err := u.desktop.Plan(ctx, in)
	if err != nil {
		return contract.Plan{}, err
	}
	p, err := u.files.Plan(ctx, in)
	if err != nil {
		return contract.Plan{}, err
	}
	joined := accountPlan{files: p, desktop: desktop, changes: append(slices.Clone(p.Changes), desktop.Changes...)}
	sum := sha256.Sum256([]byte(string(p.Digest) + "\x00" + string(desktop.Digest)))
	p.Digest = contract.Digest(hex.EncodeToString(sum[:]))
	p.ID = contract.PlanID("agent-settings-" + string(p.Digest[:16]))
	p.Changes = append([]contract.Change{}, joined.changes...)
	if len(p.Changes) == 0 && len(p.BlockedBy) == 0 { // nothing to do here at all
		p.Outcome, p.BlockedBy = desktop.Outcome, []string{reasonNoProgram}
		if u.desktop.osName == gnomeNotificationsLinuxOS { // elsewhere nobody misses that desktop
			p.BlockedBy = append(p.BlockedBy, desktop.BlockedBy...)
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.plans[p.ID] = joined
	return p, nil
}

func (u *AccountUnit) parts(p contract.Plan) (accountPlan, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	joined, ok := u.plans[p.ID]
	if !ok {
		return accountPlan{}, fmt.Errorf("%w: %s", ErrPlanUnknown, p.ID)
	}
	if !slices.Equal(p.Changes, joined.changes) {
		return accountPlan{}, fmt.Errorf("%w: plan does not match approved change set", ErrPlanDrifted)
	}
	return joined, nil
}

// Modes describes the mode of each program for a plan of u.
func (u *AccountUnit) Modes(p contract.Plan, when Moment) ([]ProgramMode, error) {
	joined, err := u.parts(p)
	if err != nil {
		return nil, err
	}
	return u.files.Modes(joined.files, when)
}

// Apply starts with the checks of the files and with the desktop. All checks come
// before the first change.
func (u *AccountUnit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	joined, err := u.parts(p)
	if err != nil {
		return err
	}
	if err := u.files.stillAsPlanned(ctx, joined.files); err != nil {
		return err
	}
	if err := u.desktop.Apply(ctx, tx, joined.desktop); err != nil {
		return err
	}
	return u.files.Apply(ctx, tx, joined.files)
}

// Verify joins the checks of the two parts. A machine without a GNOME desktop
// is judged by its files alone.
func (u *AccountUnit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	joined, err := u.parts(p)
	if err != nil {
		return contract.Result{}, err
	}
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped {
		return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeSkipped, Checks: []contract.CheckResult{
			{Name: CheckPrograms, OK: true, Detail: strings.Join(p.BlockedBy, "; ")},
		}}, nil
	}
	res, err := u.files.Verify(ctx, joined.files)
	if err != nil {
		return contract.Result{}, err
	}
	desktop, err := u.desktop.Verify(ctx, joined.desktop)
	if err != nil {
		return contract.Result{}, err
	}
	res.Checks = append(res.Checks, desktop.Checks...)
	if res.Outcome == contract.OutcomeVerified && desktop.Outcome != contract.OutcomeSkipped {
		res.Outcome = desktop.Outcome
	}
	return res, nil
}

// Revert gives each part its own changes.
func (u *AccountUnit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	files, desktop := splitChanges(r)
	if err := u.desktop.Revert(ctx, tx, desktop); err != nil {
		return err
	}
	return u.files.Revert(ctx, tx, files)
}

// splitChanges separates the files of a receipt from the desktop settings.
func splitChanges(r contract.Receipt) (files, desktop contract.Receipt) {
	files, desktop = r, r
	files.Changes, desktop.Changes = nil, nil
	for _, ch := range r.Changes {
		if filepath.IsAbs(ch.Target) {
			files.Changes = append(files.Changes, ch)
		} else {
			desktop.Changes = append(desktop.Changes, ch)
		}
	}
	return files, desktop
}

// Status reports the desktop settings. Without a GNOME desktop there is nothing
// to set, so they count as applied. What the files should hold depends on the
// answer, so the plan says whether they do.
func (u *AccountUnit) Status(ctx context.Context) (contract.Status, error) {
	st, err := u.desktop.Status(ctx)
	if err != nil {
		return contract.Status{}, err
	}
	rep, err := u.desktop.Check(ctx)
	if err != nil {
		return contract.Status{}, err
	}
	st.Applied = st.Applied || !rep.Applicable
	return st, nil
}

// StatusWithReceipt reports a desktop setting that somebody changed. A settings
// file of a program is not reported: the programs write these files themselves,
// so the plan says what is different, and the next apply sets it.
func (u *AccountUnit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	st, err := u.Status(ctx)
	if err != nil {
		return contract.Status{}, err
	}
	if last != nil {
		if _, desktop := splitChanges(*last); len(desktop.Changes) > 0 {
			return st, nil
		}
	}
	st.Drift = []string{}
	return st, nil
}
