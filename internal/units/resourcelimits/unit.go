package resourcelimits

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// Check names reported by Verify.
const (
	CheckSliceFiles          contract.CheckName = "resourcelimits.slice_files"
	CheckEffectiveProperties contract.CheckName = "resourcelimits.effective_properties"
	CheckOOMD                contract.CheckName = "resourcelimits.oomd"
	CheckOutsideProcesses    contract.CheckName = "resourcelimits.outside_processes"
	CheckUserOverrides       contract.CheckName = "resourcelimits.user_overrides"
)

const (
	osLinux        = "linux"
	sliceFilePerm  = fs.FileMode(0o644)
	dropInDirPerm  = fs.FileMode(0o755)
	maxCachedPlans = 32
	oomdTargetName = string(linux.ProviderOOMD) + ":" + string(linux.OomdServiceStateKey)
	xattrMarker    = "#xattr:"
	skipNonLinux   = "Linux agent-work ceiling runs on Linux only; macOS resource equivalents are handled separately"
	oomdKillPolicy = "kill"
	checkDetailOK  = "ok"
)

// Host abstracts Linux filesystem, systemd, cgroup and process inspection so
// the unit can be tested cleanly on both Linux and macOS without touching the
// real host.
type Host interface {
	Probe(ctx context.Context, agentAccount string) (linux.ResourceHostInfo, error)
	DiscoverOOMDVendorOverrides(ctx context.Context) ([]string, error)
	ReadFile(ctx context.Context, logicalPath string) (linux.ResourceFileState, error)
	EnsureDir(ctx context.Context, logicalDir string, perm fs.FileMode) error
	RemoveEmptyDir(ctx context.Context, logicalDir string) error
	Owner(ctx context.Context) (contract.Owner, error)
	ReloadManagers(ctx context.Context, agentAccount string, uid int) error
	EffectiveSliceProperties(ctx context.Context, agentAccount string, uid int) (linux.SliceProperties, error)
	ProcessesOutsideSlice(ctx context.Context, uid int) ([]linux.OutsideProcess, error)
	UserSliceOverrides(ctx context.Context, agentHome string, uid int) ([]linux.UserOverride, error)
}

// BackupReader is the optional backup-lookup capability exposed by in-memory
// test transactions such as contracttest.FakeTx.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// Options configures a resource-limits Unit.
type Options struct {
	// AgentAccount is the fallback agent account when accounts.agent is not set
	// in Plan inputs.
	AgentAccount string
	// Host is the Linux platform adapter (required).
	Host Host
	// OOMDProvider manages systemd-oomd.service state through Tx.SetState.
	OOMDProvider contract.StateProvider
}

// PlanDetails exposes the human-readable preview, computed ceiling and rendered
// file map for a cached PlanID.
type PlanDetails struct {
	AgentAccount    string
	Ceiling         Ceiling
	VendorOverrides []string
	Summary         string
}

type plannedFile struct {
	path   string
	want   []byte
	before linux.ResourceFileState
}

type planBundle struct {
	account      linux.AccountInfo
	ceiling      Ceiling
	files        []plannedFile
	vendorPaths  []string
	oomdBefore   string
	oomdNeedsSet bool
	summary      string
}

// Unit implements contract.Unit for contract.UnitResourceLimits (EPC-010, TSK-030).
type Unit struct {
	defaultAgent string
	host         Host
	oomdProvider contract.StateProvider

	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a resource-limits Unit.
func New(opts Options) (*Unit, error) {
	if opts.Host == nil {
		return nil, fmt.Errorf("%w: host adapter is required", ErrInvalidConfig)
	}
	if opts.AgentAccount != "" {
		if err := linux.ValidateUnixAccount(opts.AgentAccount); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}
	}
	return &Unit{
		defaultAgent: opts.AgentAccount,
		host:         opts.Host,
		oomdProvider: opts.OOMDProvider,
		plans:        make(map[contract.PlanID]planBundle),
	}, nil
}

// ID returns contract.UnitResourceLimits.
func (*Unit) ID() contract.UnitID { return contract.UnitResourceLimits }

// Describe declares the files and state keys the resource-limits unit may touch.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	vendorOverrides, err := u.host.DiscoverOOMDVendorOverrides(ctx)
	if err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	paths := make([]string, 0, 2+len(vendorOverrides))
	paths = append(paths, linux.AgentParentSliceDropInPath, linux.AgentWorkSlicePath)
	paths = append(paths, vendorOverrides...)
	slices.Sort(paths)
	paths = slices.Compact(paths)

	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitBaseline},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     paths,
		OwnedStateKeys: []contract.StateKey{linux.OomdServiceStateKey},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// PlanDetails returns the computed ceiling and formatted preview text for id.
func (u *Unit) PlanDetails(id contract.PlanID) (PlanDetails, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.plans[id]
	if !ok {
		return PlanDetails{}, false
	}
	return PlanDetails{
		AgentAccount:    b.account.Name,
		Ceiling:         b.ceiling,
		VendorOverrides: slices.Clone(b.vendorPaths),
		Summary:         b.summary,
	}, true
}

// Plan probes host RAM, CPU cores, role and systemd-oomd status, computes the
// reserve-based ceiling with labelled overrides, and binds each planned change
// to its before and after digests.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if in.Platform.OS != "" && in.Platform.OS != osLinux {
		outcome := contract.OutcomeSkipped
		sum := digestBytes([]byte("skip:" + in.Platform.OS))
		return contract.Plan{
			ID:          contract.PlanID("resource-limits-skip-" + string(sum[:12])),
			Unit:        u.ID(),
			Digest:      sum,
			Changes:     []contract.Change{},
			NonDefaults: []contract.ConfigKey{},
			BlockedBy:   []string{skipNonLinux},
			CannotUndo:  []string{},
			Outcome:     &outcome,
		}, nil
	}

	cfg, err := ParseConfig(in.Config, u.defaultAgent)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	info, err := u.host.Probe(ctx, cfg.AgentAccount)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %w", u.ID(), ErrPrecondition, err)
	}

	ceiling, err := ComputeCeiling(HostSpec{
		MemTotalKiB:   info.MemTotalKiB,
		CPUCores:      info.CPUCores,
		Role:          info.Role,
		RoleReason:    info.RoleReason,
		OOMDAvailable: info.OOMD.Available,
	}, cfg)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	desired := []struct {
		path string
		data []byte
	}{
		{path: linux.AgentParentSliceDropInPath, data: RenderAgentParentDropIn(ceiling)},
		{path: linux.AgentWorkSlicePath, data: RenderAgentWorkSlice(info.Account.Name, ceiling)},
	}
	var vendorPaths []string
	if ceiling.OOMDEnabled {
		vendorPaths = slices.Clone(info.OOMD.VendorOverrides)
		slices.Sort(vendorPaths)
		for _, ov := range vendorPaths {
			desired = append(desired, struct {
				path string
				data []byte
			}{path: ov, data: RenderOOMDVendorOverride(ov)})
		}
	}

	files := make([]plannedFile, 0, len(desired))
	changes := make([]contract.Change, 0, len(desired)+1)
	for _, item := range desired {
		st, readErr := u.host.ReadFile(ctx, item.path)
		if readErr != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), readErr)
		}
		if st.Exists && (st.Symlink || !st.Regular) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s", u.ID(), ErrUnsafeTarget, item.path)
		}
		files = append(files, plannedFile{path: item.path, want: item.data, before: st})
		changes = append(changes, buildFileChange(item.path, st, item.data))
	}

	oomdBefore := linux.CanonicalOomdState(info.OOMD.Enabled, info.OOMD.Active)
	oomdNeedsSet := false
	if ceiling.OOMDEnabled {
		oomdAction := contract.ActionNone
		if !info.OOMD.Enabled || !info.OOMD.Active {
			oomdNeedsSet = true
			oomdAction = contract.ActionSet
		}
		changes = append(changes, contract.Change{
			Target: oomdTargetName,
			Action: oomdAction,
			Before: digestBytes([]byte(oomdBefore)),
			After:  digestBytes([]byte(linux.OomdStateEnabledActive)),
			Risk:   contract.RiskMedium,
		})
	}

	b := planBundle{
		account:      info.Account,
		ceiling:      ceiling,
		files:        files,
		vendorPaths:  vendorPaths,
		oomdBefore:   oomdBefore,
		oomdNeedsSet: oomdNeedsSet,
		summary:      ceiling.FormatPlan(info.Account.Name, len(vendorPaths)),
	}
	planID, planDigest := computePlanID(b)
	u.cachePlan(planID, b)

	return contract.Plan{
		ID:          planID,
		Unit:        u.ID(),
		Digest:      planDigest,
		Changes:     changes,
		NonDefaults: slices.Clone(ceiling.NonDefaults),
		BlockedBy:   []string{},
		CannotUndo:  []string{},
	}, nil
}

// Apply verifies pre-apply state has not drifted, writes the slice and vendor
// oomd override drop-ins through tx, enables systemd-oomd when configured, and
// reloads systemd managers.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() {
		return fmt.Errorf("%w: %w: plan belongs to %q", contract.ErrApplyPreflight, ErrInvalidConfig, p.Unit)
	}
	if isSkippedPlan(p) {
		return nil
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}

	// Pre-apply drift and symlink check before any mutation.
	for _, f := range b.files {
		if err := verifyFileUnchanged(ctx, u.host, f.path, f.before); err != nil {
			return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
		}
	}
	if b.ceiling.OOMDEnabled && b.oomdNeedsSet && u.oomdProvider == nil {
		return fmt.Errorf("%w: %w: systemd-oomd state provider is required", contract.ErrApplyPreflight, ErrPrecondition)
	}

	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}

	mutated := false
	for _, f := range b.files {
		if f.before.Exists && bytes.Equal(f.before.Data, f.want) {
			continue
		}
		if err := u.host.EnsureDir(ctx, filepath.Dir(f.path), dropInDirPerm); err != nil {
			return fmt.Errorf("apply %s: ensure dir for %s: %w", u.ID(), f.path, err)
		}
		perm := sliceFilePerm
		if f.before.Exists && f.before.Mode != 0 {
			perm = f.before.Mode
		}
		if err := tx.WriteFile(ctx, f.path, f.want, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), f.path, err)
		}
		mutated = true
	}

	if b.ceiling.OOMDEnabled && b.oomdNeedsSet {
		if err := tx.SetState(ctx, u.oomdProvider, linux.OomdServiceStateKey, contract.State{Value: linux.OomdStateEnabledActive}); err != nil {
			return fmt.Errorf("apply %s: enable %s: %w", u.ID(), linux.OomdServiceStateKey, err)
		}
		mutated = true
	}

	if mutated {
		if err := u.host.ReloadManagers(ctx, b.account.Name, b.account.UID); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}

	tx.Emit(contract.Event{
		Kind: contract.EventOutput,
		Text: fmt.Sprintf("applied agent-work ceiling for %s: MemoryMax=%dK MemoryHigh=%dK CPUQuota=%d%% CPUWeight=%d",
			b.account.Name, b.ceiling.MemoryMaxKiB, b.ceiling.MemoryHighKiB, b.ceiling.CPUQuotaPercent, b.ceiling.CPUWeight),
	})
	if !b.ceiling.OOMDEnabled {
		tx.Emit(contract.Event{
			Kind: contract.EventWarning,
			Text: "oomd fallback: " + b.ceiling.OOMDFallback,
		})
	}
	return nil
}

// Verify checks the installed slice files, live effective systemd properties,
// systemd-oomd state (or documented fallback), any agent work started outside
// agent-work.slice, and any user-level override that outranks /etc/systemd/user.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() {
		return contract.Result{}, fmt.Errorf("verify %s: %w: plan belongs to %q", u.ID(), ErrInvalidConfig, p.Unit)
	}
	if isSkippedPlan(p) {
		return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeSkipped}, nil
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	// 1. Installed slice and oomd override files match the approved bytes.
	var fileIssues []string
	for _, f := range b.files {
		st, readErr := u.host.ReadFile(ctx, f.path)
		if readErr != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), readErr)
		}
		if !st.Exists || st.Symlink || !st.Regular || !bytes.Equal(st.Data, f.want) {
			fileIssues = append(fileIssues, f.path+" missing, unsafe, or differs from approved plan")
		}
	}

	// 2. Effective systemd properties on agent-work.slice and agent.slice.
	var propIssues []string
	props, propErr := u.host.EffectiveSliceProperties(ctx, b.account.Name, b.account.UID)
	if propErr != nil {
		propIssues = append(propIssues, propErr.Error())
	} else {
		wantMaxBytes := b.ceiling.MemoryMaxKiB * 1024
		wantHighBytes := b.ceiling.MemoryHighKiB * 1024
		wantQuotaUSec := uint64(b.ceiling.CPUQuotaPercent) * 10_000 //nolint:gosec // CPUQuotaPercent >= 100
		wantTasks := uint64(b.ceiling.TasksMax)                     //nolint:gosec // TasksMax >= 4096
		wantWeight := uint64(b.ceiling.CPUWeight)                   //nolint:gosec // CPUWeight >= 1

		if props.MemoryMaxBytes != wantMaxBytes {
			propIssues = append(propIssues, fmt.Sprintf("MemoryMax=%d (want %d)", props.MemoryMaxBytes, wantMaxBytes))
		}
		if props.MemoryHighBytes != wantHighBytes {
			propIssues = append(propIssues, fmt.Sprintf("MemoryHigh=%d (want %d)", props.MemoryHighBytes, wantHighBytes))
		}
		if props.TasksMax != wantTasks {
			propIssues = append(propIssues, fmt.Sprintf("TasksMax=%d (want %d)", props.TasksMax, wantTasks))
		}
		if props.CPUQuotaPerSecUSec != wantQuotaUSec {
			propIssues = append(propIssues, fmt.Sprintf("CPUQuotaPerSecUSec=%d (want %d)", props.CPUQuotaPerSecUSec, wantQuotaUSec))
		}
		if props.CPUWeight != wantWeight {
			propIssues = append(propIssues, fmt.Sprintf("agent.slice CPUWeight=%d (want %d)", props.CPUWeight, wantWeight))
		}
		if b.ceiling.OOMDEnabled {
			if props.ManagedOOMMemoryPressure != oomdKillPolicy {
				propIssues = append(propIssues, fmt.Sprintf("ManagedOOMMemoryPressure=%q (want %q)", props.ManagedOOMMemoryPressure, oomdKillPolicy))
			}
			wantLimit := fmt.Sprintf("%d%%", b.ceiling.OOMDPressurePercent)
			if props.ManagedOOMPressureLimit != wantLimit {
				propIssues = append(propIssues, fmt.Sprintf("ManagedOOMMemoryPressureLimit=%q (want %q)", props.ManagedOOMPressureLimit, wantLimit))
			}
		}
	}

	// 3. systemd-oomd state or documented fallback.
	var oomdIssues []string
	oomdDetail := checkDetailOK
	if b.ceiling.OOMDEnabled {
		if u.oomdProvider != nil {
			st, readErr := u.oomdProvider.Read(ctx, linux.OomdServiceStateKey)
			if readErr != nil {
				oomdIssues = append(oomdIssues, readErr.Error())
			} else if st.Value != linux.OomdStateEnabledActive {
				oomdIssues = append(oomdIssues, fmt.Sprintf("systemd-oomd.service is %q (want %q)", st.Value, linux.OomdStateEnabledActive))
			}
		}
	} else {
		oomdDetail = "fallback: " + b.ceiling.OOMDFallback
	}
	if len(oomdIssues) > 0 {
		oomdDetail = strings.Join(oomdIssues, "; ")
	}

	// 4. Work started outside agent-work.slice (AC-3).
	outside, err := u.host.ProcessesOutsideSlice(ctx, b.account.UID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	var outsideIssues []string
	for _, proc := range outside {
		outsideIssues = append(outsideIssues, fmt.Sprintf("pid %d (%s) runs outside %s in %s", proc.PID, proc.Name, linux.AgentWorkSliceName, proc.Cgroup))
	}

	// 5. User-level overrides that outrank /etc/systemd/user/ (AC-3).
	overrides, err := u.host.UserSliceOverrides(ctx, b.account.HomeDir, b.account.UID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	var overrideIssues []string
	for _, ov := range overrides {
		overrideIssues = append(overrideIssues, fmt.Sprintf("user-level override %s outranks /etc/systemd/user/%s", ov.Path, ov.Unit))
	}

	checks := []contract.CheckResult{
		{Name: CheckSliceFiles, OK: len(fileIssues) == 0, Detail: detailOrOK(fileIssues)},
		{Name: CheckEffectiveProperties, OK: len(propIssues) == 0, Detail: detailOrOK(propIssues)},
		{Name: CheckOOMD, OK: len(oomdIssues) == 0, Detail: oomdDetail},
		{Name: CheckOutsideProcesses, OK: len(outsideIssues) == 0, Detail: detailOrOK(outsideIssues)},
		{Name: CheckUserOverrides, OK: len(overrideIssues) == 0, Detail: detailOrOK(overrideIssues)},
	}

	outcome := contract.OutcomeVerified
	for _, ch := range checks {
		if !ch.OK {
			outcome = contract.OutcomeFailed
			break
		}
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates post-apply drift and backups before mutating anything,
// then restores every managed slice file, vendor oomd override and oomd service
// state byte-for-byte to its pre-apply state. It is retry-safe if interrupted
// mid-revert.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() {
		return fmt.Errorf("revert %s: %w: receipt belongs to %q", u.ID(), ErrInvalidConfig, r.Unit)
	}
	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}

	fileTx, _ := tx.(contract.FileTx)
	backupReader, _ := tx.(BackupReader)

	preloadedFiles := make(map[int][]byte, len(r.Changes))
	preloadedOOMD := make(map[int]string, 1)
	alreadyDone := make([]bool, len(r.Changes))

	for i, ch := range r.Changes {
		if strings.Contains(ch.Target, xattrMarker) {
			alreadyDone[i] = true
			continue
		}
		if ch.Target == oomdTargetName {
			if ch.Action != contract.ActionSet {
				alreadyDone[i] = true
				continue
			}
			if u.oomdProvider == nil {
				return fmt.Errorf("revert %s: %w: systemd-oomd state provider is required", u.ID(), ErrPrecondition)
			}
			priorState, resolveErr := resolvePriorOOMDState(ch, backupReader)
			if resolveErr != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), resolveErr)
			}
			curState, readErr := u.oomdProvider.Read(ctx, linux.OomdServiceStateKey)
			if readErr != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), linux.OomdServiceStateKey, readErr)
			}
			if curState.Value == priorState {
				alreadyDone[i] = true
				continue
			}
			preloadedOOMD[i] = priorState
			continue
		}

		switch ch.Action {
		case contract.ActionCreate:
			cur, readErr := u.host.ReadFile(ctx, ch.Target)
			if readErr != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, readErr)
			}
			if !cur.Exists {
				alreadyDone[i] = true
				continue
			}
			if cur.Symlink || !cur.Regular || (ch.After != "" && digestBytes(cur.Data) != ch.After) {
				return fmt.Errorf("revert %s: %w: %s changed after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
		case contract.ActionReplace:
			orig, loadErr := readFileBackup(ctx, r.RunID, ch, fileTx, backupReader)
			if loadErr != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), loadErr)
			}
			if ch.Before != "" && digestBytes(orig) != ch.Before {
				return fmt.Errorf("revert %s: %w: backup for %s does not match receipt before digest", u.ID(), ErrChecksumMismatch, ch.Target)
			}
			cur, readErr := u.host.ReadFile(ctx, ch.Target)
			if readErr != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, readErr)
			}
			if !cur.Exists || cur.Symlink || !cur.Regular {
				return fmt.Errorf("revert %s: %w: %s changed after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if bytes.Equal(cur.Data, orig) {
				alreadyDone[i] = true
				continue
			}
			if ch.After != "" && digestBytes(cur.Data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s changed after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			preloadedFiles[i] = orig
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
			alreadyDone[i] = true
		}
	}

	mutated := false
	for i := len(r.Changes) - 1; i >= 0; i-- {
		if alreadyDone[i] {
			continue
		}
		ch := r.Changes[i]
		if ch.Target == oomdTargetName {
			priorState := preloadedOOMD[i]
			if err := tx.SetState(ctx, u.oomdProvider, linux.OomdServiceStateKey, contract.State{Value: priorState}); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), linux.OomdServiceStateKey, err)
			}
			mutated = true
			continue
		}
		switch ch.Action {
		case contract.ActionCreate:
			if err := tx.Remove(ctx, ch.Target); err != nil {
				return fmt.Errorf("revert %s: remove %s: %w", u.ID(), ch.Target, err)
			}
			dir := filepath.Dir(ch.Target)
			if isManagedDropInDir(dir) {
				if err := u.host.RemoveEmptyDir(ctx, dir); err != nil {
					return fmt.Errorf("revert %s: remove empty dir %s: %w", u.ID(), dir, err)
				}
			}
			mutated = true
		case contract.ActionReplace:
			perm := sliceFilePerm
			if cur, readErr := u.host.ReadFile(ctx, ch.Target); readErr == nil && cur.Exists && cur.Regular && cur.Mode != 0 {
				perm = cur.Mode
			}
			if err := tx.WriteFile(ctx, ch.Target, preloadedFiles[i], perm, owner); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
			}
			mutated = true
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}

	if mutated {
		if acct, ok := u.reloadAccountForReceipt(r.PlanDigest); ok {
			if err := u.host.ReloadManagers(ctx, acct.Name, acct.UID); err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
		}
	}
	return nil
}

// Status reports whether both agent-work.slice and the agent.slice drop-in are
// currently present on the machine.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	work, err := u.host.ReadFile(ctx, linux.AgentWorkSlicePath)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	parent, err := u.host.ReadFile(ctx, linux.AgentParentSliceDropInPath)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	drift := []string{}
	if work.Exists != parent.Exists {
		if !work.Exists {
			drift = append(drift, linux.AgentWorkSlicePath+" missing")
		}
		if !parent.Exists {
			drift = append(drift, linux.AgentParentSliceDropInPath+" missing")
		}
	}
	if work.Symlink {
		drift = append(drift, linux.AgentWorkSlicePath+" is a symbolic link")
	}
	if parent.Symlink {
		drift = append(drift, linux.AgentParentSliceDropInPath+" is a symbolic link")
	}
	return contract.Status{
		Unit:    u.ID(),
		Applied: work.Exists && work.Regular && parent.Exists && parent.Regular && len(drift) == 0,
		Drift:   drift,
	}, nil
}

func (u *Unit) reloadAccountForReceipt(planDigest contract.Digest) (linux.AccountInfo, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, id := range u.order {
		b := u.plans[id]
		if _, d := computePlanID(b); d == planDigest {
			return b.account, true
		}
	}
	if len(u.order) > 0 {
		return u.plans[u.order[len(u.order)-1]].account, true
	}
	return linux.AccountInfo{}, false
}

func (u *Unit) cachePlan(id contract.PlanID, b planBundle) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, exists := u.plans[id]; !exists {
		if len(u.order) >= maxCachedPlans {
			delete(u.plans, u.order[0])
			u.order = u.order[1:]
		}
		u.order = append(u.order, id)
	}
	u.plans[id] = b
}

func (u *Unit) lookup(id contract.PlanID) (planBundle, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.plans[id]
	if !ok {
		return planBundle{}, fmt.Errorf("%w: %s", ErrPlanUnknown, id)
	}
	return b, nil
}

func readFileBackup(
	ctx context.Context,
	runID contract.RunID,
	ch contract.AppliedChange,
	fileTx contract.FileTx,
	backupReader BackupReader,
) ([]byte, error) {
	if fileTx != nil && runID != "" {
		orig, err := fileTx.ReadBackup(ctx, runID, ch.Target)
		if err != nil {
			return nil, fmt.Errorf("read backup for %s: %w", ch.Target, err)
		}
		if orig == nil {
			return nil, fmt.Errorf("%w: backup for %s is absent", ErrBackupMissing, ch.Target)
		}
		return orig, nil
	}
	if backupReader != nil {
		orig, ok := backupReader.Backup(ch.Backup)
		if !ok {
			return nil, fmt.Errorf("%w: backup %s for %s", ErrBackupMissing, ch.Backup, ch.Target)
		}
		return orig, nil
	}
	return nil, fmt.Errorf("%w: no backup reader available for %s", ErrBackupMissing, ch.Target)
}

func resolvePriorOOMDState(ch contract.AppliedChange, backupReader BackupReader) (string, error) {
	if backupReader != nil && ch.Backup != "" {
		if raw, ok := backupReader.Backup(ch.Backup); ok {
			var snap struct {
				Version int    `json:"version"`
				State   string `json:"state"`
			}
			if err := json.Unmarshal(raw, &snap); err == nil {
				if _, _, valid := linux.ParseOomdState(snap.State); valid {
					return snap.State, nil
				}
			}
			if _, _, valid := linux.ParseOomdState(string(raw)); valid {
				return string(raw), nil
			}
		}
	}
	for _, candidate := range []string{
		linux.OomdStateDisabledInactive,
		linux.OomdStateDisabledActive,
		linux.OomdStateEnabledInactive,
		linux.OomdStateEnabledActive,
	} {
		if ch.Before != "" && digestBytes([]byte(candidate)) == ch.Before {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: cannot determine prior %s state from receipt", ErrBackupMissing, linux.OomdServiceStateKey)
}

func isManagedDropInDir(dir string) bool {
	return dir == linux.AgentParentSliceDir ||
		dir == "/etc/systemd/system/user@.service.d" ||
		dir == "/etc/systemd/system/-.slice.d"
}

func isSkippedPlan(p contract.Plan) bool {
	return p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped && len(p.Changes) == 0
}

func buildFileChange(target string, before linux.ResourceFileState, want []byte) contract.Change {
	after := digestBytes(want)
	if !before.Exists {
		return contract.Change{Target: target, Action: contract.ActionCreate, After: after, Risk: contract.RiskMedium}
	}
	beforeDigest := digestBytes(before.Data)
	if beforeDigest == after {
		return contract.Change{Target: target, Action: contract.ActionNone, Before: beforeDigest, After: after, Risk: contract.RiskLow}
	}
	return contract.Change{Target: target, Action: contract.ActionReplace, Before: beforeDigest, After: after, Risk: contract.RiskMedium}
}

func verifyFileUnchanged(ctx context.Context, host Host, path string, planned linux.ResourceFileState) error {
	cur, err := host.ReadFile(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if cur.Symlink {
		return fmt.Errorf("%w: %s is a symbolic link", ErrUnsafeTarget, path)
	}
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || !bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	h := sha256.New()
	_, _ = h.Write([]byte(b.account.Name + "\x00"))
	_, _ = h.Write([]byte(b.summary + "\x00"))
	_, _ = h.Write([]byte(b.oomdBefore + "\x00"))
	if b.oomdNeedsSet {
		_, _ = h.Write([]byte("oomd-set=1\x00"))
	} else {
		_, _ = h.Write([]byte("oomd-set=0\x00"))
	}
	for _, f := range b.files {
		_, _ = h.Write([]byte(f.path + "\x00"))
		_, _ = h.Write(f.want)
		_, _ = h.Write([]byte{0})
		if f.before.Exists {
			_, _ = h.Write([]byte("1:"))
			_, _ = h.Write(f.before.Data)
		} else {
			_, _ = h.Write([]byte("0:"))
		}
		_, _ = h.Write([]byte{0})
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return contract.PlanID("resource-limits-" + sum[:16]), contract.Digest(sum)
}

func digestBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func detailOrOK(issues []string) string {
	if len(issues) == 0 {
		return checkDetailOK
	}
	return strings.Join(issues, "; ")
}
