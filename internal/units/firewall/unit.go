package firewall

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
)

const (
	avahiFilePerm   = fs.FileMode(0o644)
	planIDPrefix    = "firewall-"
	planIDDigestLen = 16
)

// BackupReader is the optional transaction view Revert needs to put back a
// file that Apply replaced.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// SettingSummary explains the active firewall.mdns value, its default, reason,
// source, and what stops working when off (TSK-038 AC-4).
type SettingSummary struct {
	Key          contract.ConfigKey
	Value        MDNSMode
	Default      MDNSMode
	IsDefault    bool
	Reason       string
	StopsWorking string
	SourceRef    string
}

// Report is the plan's explanation: the mDNS setting, resolved interfaces,
// what stays off (including mesh-VPN interfaces), and OS-specific gaps.
type Report struct {
	OS                   string
	Setting              SettingSummary
	AllowedInterfaces    []string
	DeniedMeshInterfaces []string
	AvahiEnabled         bool
	MacOSStealthMode     bool
	Gaps                 []string
	Notes                []string
}

type build struct {
	os           string
	cfg          Config
	preset       PresetDefault
	allowIfaces  []string
	deniedMesh   []string
	avahiBytes   []byte
	avahiBefore  contract.Digest
	avahiAction  contract.ChangeAction
	avahiPerm    fs.FileMode
	avahiWantSvc ServiceStatus
	ufwWant      contract.State
	appfwWant    contract.State
	gaps         []string
	notes        []string
	blocked      []string
}

// Unit implements contract.Unit for contract.UnitFirewall (TSK-038, EPC-015 AC-11).
type Unit struct {
	host Host

	mu        sync.Mutex
	planned   map[contract.PlanID]*build
	snapshots map[contract.RunID]*revertRecord
}

type revertRecord struct {
	os           string
	ufwSnap      *contract.Snapshot
	appfwSnap    *contract.Snapshot
	avahiPrevSvc *ServiceStatus
}

var _ contract.Unit = (*Unit)(nil)

// New returns a firewall unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:      host,
		planned:   map[contract.PlanID]*build{},
		snapshots: map[contract.RunID]*revertRecord{},
	}
}

// ID returns contract.UnitFirewall.
func (u *Unit) ID() contract.UnitID { return contract.UnitFirewall }

// Describe declares the firewall unit's root scope, file targets, and state keys.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	osName := u.host.OS()
	switch osName {
	case osLinux:
		return contract.Description{
			Unit:           u.ID(),
			Scope:          contract.ScopeRoot,
			DependsOn:      []contract.UnitID{contract.UnitPackages},
			Capabilities:   []contract.Capability{},
			OwnedPaths:     []string{AvahiConfigPath},
			OwnedStateKeys: []contract.StateKey{StateKeyUFWMDNS, StateKeyAvahiService},
			Irreversible:   []string{},
			DeclaredEnv:    []string{},
		}, nil
	case osMacOS:
		return contract.Description{
			Unit:           u.ID(),
			Scope:          contract.ScopeRoot,
			DependsOn:      []contract.UnitID{contract.UnitPackages},
			Capabilities:   []contract.Capability{},
			OwnedPaths:     []string{},
			OwnedStateKeys: []contract.StateKey{StateKeyAppFirewallMDNS},
			Irreversible:   []string{},
			DeclaredEnv:    []string{},
		}, nil
	default:
		return contract.Description{}, fmt.Errorf("describe %s: %w: %q", u.ID(), ErrUnsupportedOS, osName)
	}
}

// Explain returns the full plan explanation: active setting, default reason,
// what stops working when off, interfaces allowed/denied, and macOS gaps.
func (u *Unit) Explain(ctx context.Context, in contract.Inputs) (Report, error) {
	b, err := u.build(ctx, in)
	if err != nil {
		return Report{}, fmt.Errorf("explain %s: %w", u.ID(), err)
	}
	return Report{
		OS: b.os,
		Setting: SettingSummary{
			Key:          ConfigKeyMDNS,
			Value:        b.cfg.Mode,
			Default:      b.preset.MDNS,
			IsDefault:    b.cfg.Mode == b.preset.MDNS,
			Reason:       b.preset.Reason,
			StopsWorking: b.preset.StopsWorking,
			SourceRef:    b.preset.SourceRef,
		},
		AllowedInterfaces:    slices.Clone(b.allowIfaces),
		DeniedMeshInterfaces: slices.Clone(b.deniedMesh),
		AvahiEnabled:         b.avahiWantSvc.Enabled,
		MacOSStealthMode:     desiredAppFirewallState(b.cfg.Mode).StealthMode,
		Gaps:                 slices.Clone(b.gaps),
		Notes:                slices.Clone(b.notes),
	}, nil
}

// Plan validates the mDNS configuration and computes the exact file and state changes.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	b, err := u.build(ctx, in)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	var changes []contract.Change
	switch b.os {
	case osLinux:
		changes = append(changes,
			contract.Change{
				Target: AvahiConfigPath,
				Action: b.avahiAction,
				Before: b.avahiBefore,
				After:  digestBytes(b.avahiBytes),
				Risk:   contract.RiskMedium,
			},
			contract.Change{
				Target: string(StateKeyUFWMDNS),
				Action: contract.ActionSet,
				After:  digestBytes([]byte(b.ufwWant.Value)),
				Risk:   contract.RiskHigh,
			},
			contract.Change{
				Target: string(StateKeyAvahiService),
				Action: contract.ActionSet,
				After:  digestBytes([]byte(fmt.Sprintf("enabled=%t,running=%t", b.avahiWantSvc.Enabled, b.avahiWantSvc.Running))),
				Risk:   contract.RiskMedium,
			},
		)
	case osMacOS:
		changes = append(changes, contract.Change{
			Target: string(StateKeyAppFirewallMDNS),
			Action: contract.ActionSet,
			After:  digestBytes([]byte(b.appfwWant.Value)),
			Risk:   contract.RiskHigh,
		})
	}

	nonDefaults := b.cfg.NonDefaults
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}
	blocked := b.blocked
	if blocked == nil {
		blocked = []string{}
	}
	p := contract.Plan{
		Unit:        u.ID(),
		Changes:     changes,
		NonDefaults: nonDefaults,
		BlockedBy:   blocked,
		CannotUndo:  []string{},
	}
	d, err := planDigest(p)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	p.Digest = d
	p.ID = contract.PlanID(planIDPrefix + string(d)[:planIDDigestLen])

	u.mu.Lock()
	u.planned[p.ID] = b
	u.mu.Unlock()
	return p, nil
}

// Apply enforces the EPC-015 dead-man gate (when configured), verifies no
// pre-apply file drift, snapshots prior firewall state, and applies the plan.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if len(p.BlockedBy) > 0 {
		return fmt.Errorf("apply %s: %w: %v", u.ID(), ErrBlocked, p.BlockedBy)
	}
	if err := u.requireDeadMan(ctx); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}

	switch b.os {
	case osLinux:
		return u.applyLinux(ctx, tx, p, b)
	case osMacOS:
		return u.applyMacOS(ctx, tx, p, b)
	default:
		return fmt.Errorf("apply %s: %w: %q", u.ID(), ErrUnsupportedOS, b.os)
	}
}

func (u *Unit) applyLinux(ctx context.Context, tx contract.Tx, p contract.Plan, b *build) error {
	ufwProv := u.host.UFWProvider()
	if ufwProv == nil {
		return fmt.Errorf("apply %s: %w: Linux host has no UFW provider", u.ID(), ErrInvalidConfig)
	}
	ufwSnap, err := ufwProv.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: snapshot UFW: %w", u.ID(), err)
	}
	prevSvc, err := u.host.ServiceState(ctx, AvahiServiceName)
	if err != nil {
		return fmt.Errorf("apply %s: read service %s: %w", u.ID(), AvahiServiceName, err)
	}

	if b.avahiAction == contract.ActionCreate || b.avahiAction == contract.ActionReplace {
		cur, err := u.host.ReadFile(ctx, AvahiConfigPath)
		if err != nil {
			return fmt.Errorf("apply %s: read %s: %w", u.ID(), AvahiConfigPath, err)
		}
		if b.avahiAction == contract.ActionCreate && cur.Exists {
			return fmt.Errorf("apply %s: %w: %s appeared after plan", u.ID(), ErrPlanDrifted, AvahiConfigPath)
		}
		if b.avahiAction == contract.ActionReplace {
			if !cur.Exists || cur.Symlink || !cur.Regular || digestBytes(cur.Data) != b.avahiBefore {
				return fmt.Errorf("apply %s: %w: %s changed after plan", u.ID(), ErrPlanDrifted, AvahiConfigPath)
			}
		}
		if err := tx.WriteFile(ctx, AvahiConfigPath, b.avahiBytes, b.avahiPerm, contract.Owner{UID: 0, GID: 0}); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), AvahiConfigPath, err)
		}
	}

	if err := tx.SetState(ctx, ufwProv, StateKeyUFWMDNS, b.ufwWant); err != nil {
		return fmt.Errorf("apply %s: set UFW state: %w", u.ID(), err)
	}
	if err := tx.Service(ctx, contract.ServiceState{
		Name:    AvahiServiceName,
		Enabled: b.avahiWantSvc.Enabled,
		Running: b.avahiWantSvc.Running,
	}); err != nil {
		return fmt.Errorf("apply %s: set service %s: %w", u.ID(), AvahiServiceName, err)
	}

	u.mu.Lock()
	u.snapshots[contract.RunID(p.ID)] = &revertRecord{
		os:           osLinux,
		ufwSnap:      &ufwSnap,
		avahiPrevSvc: &prevSvc,
	}
	u.mu.Unlock()
	return nil
}

func (u *Unit) applyMacOS(ctx context.Context, tx contract.Tx, p contract.Plan, b *build) error {
	prov := u.host.AppFirewallProvider()
	if prov == nil {
		return fmt.Errorf("apply %s: %w: macOS host has no Application Firewall provider", u.ID(), ErrInvalidConfig)
	}
	snap, err := prov.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: snapshot Application Firewall: %w", u.ID(), err)
	}
	if err := tx.SetState(ctx, prov, StateKeyAppFirewallMDNS, b.appfwWant); err != nil {
		return fmt.Errorf("apply %s: set Application Firewall state: %w", u.ID(), err)
	}
	u.mu.Lock()
	u.snapshots[contract.RunID(p.ID)] = &revertRecord{
		os:        osMacOS,
		appfwSnap: &snap,
	}
	u.mu.Unlock()
	return nil
}

// Verify reads the live firewall, avahi, and daemon state via CheckDoctor.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	rep, err := CheckDoctor(ctx, u.host, b.cfg)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	byCheck := map[contract.CheckName][]string{}
	for _, f := range rep.Findings {
		byCheck[f.Check] = append(byCheck[f.Check], f.Message)
	}

	var checkOrder []contract.CheckName
	if b.os == osLinux {
		checkOrder = []contract.CheckName{CheckUFWMDNS, CheckAvahiConfig, CheckAvahiService, CheckLANDrift}
	} else {
		checkOrder = []contract.CheckName{CheckAppFirewallMDNS}
	}

	checks := make([]contract.CheckResult, 0, len(checkOrder))
	for _, name := range checkOrder {
		msgs := byCheck[name]
		detail := "ok"
		if len(msgs) > 0 {
			detail = strings.Join(msgs, "; ")
		}
		checks = append(checks, contract.CheckResult{
			Name:   name,
			OK:     len(msgs) == 0,
			Detail: detail,
		})
	}

	outcome := contract.OutcomeVerified
	if !rep.OK() {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{
		Unit:    u.ID(),
		Outcome: outcome,
		Checks:  checks,
	}, nil
}

// Revert restores the exact pre-apply UFW/Application Firewall state,
// /etc/avahi/avahi-daemon.conf bytes, and avahi-daemon service state, refusing
// to clobber post-apply file edits.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := u.requireDeadMan(ctx); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}

	// Pre-flight check file targets for post-apply edits before mutating anything.
	for _, ch := range r.Changes {
		if ch.Target != AvahiConfigPath {
			continue
		}
		if (ch.Action == contract.ActionCreate || ch.Action == contract.ActionReplace) && ch.After != "" {
			cur, err := u.host.ReadFile(ctx, ch.Target)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.Exists || cur.Symlink || !cur.Regular || digestBytes(cur.Data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
		}
	}

	u.mu.Lock()
	rec := u.snapshots[r.RunID]
	u.mu.Unlock()

	reader, _ := tx.(BackupReader)
	for i := len(r.Changes) - 1; i >= 0; i-- {
		ch := r.Changes[i]
		switch ch.Target {
		case AvahiConfigPath:
			switch ch.Action {
			case contract.ActionCreate:
				if err := tx.Remove(ctx, ch.Target); err != nil {
					return fmt.Errorf("revert %s: remove %s: %w", u.ID(), ch.Target, err)
				}
			case contract.ActionReplace:
				if reader == nil {
					return fmt.Errorf("revert %s: %w: transaction has no backup reader for %s", u.ID(), ErrBackupMissing, ch.Target)
				}
				orig, ok := reader.Backup(ch.Backup)
				if !ok {
					return fmt.Errorf("revert %s: %w: backup %s for %s", u.ID(), ErrBackupMissing, ch.Backup, ch.Target)
				}
				perm := avahiFilePerm
				if cur, err := u.host.ReadFile(ctx, ch.Target); err == nil && cur.Exists && cur.Regular && cur.Mode != 0 {
					perm = cur.Mode
				}
				if err := tx.WriteFile(ctx, ch.Target, orig, perm, contract.Owner{UID: 0, GID: 0}); err != nil {
					return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
				}
			case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
			}
		case string(StateKeyUFWMDNS):
			if rec == nil || rec.ufwSnap == nil {
				return fmt.Errorf("revert %s: %w: UFW snapshot for run %s", u.ID(), ErrBackupMissing, r.RunID)
			}
			if err := u.host.UFWProvider().Restore(ctx, *rec.ufwSnap); err != nil {
				return fmt.Errorf("revert %s: restore UFW: %w", u.ID(), err)
			}
		case string(StateKeyAvahiService):
			if rec == nil || rec.avahiPrevSvc == nil {
				return fmt.Errorf("revert %s: %w: avahi service state for run %s", u.ID(), ErrBackupMissing, r.RunID)
			}
			if err := tx.Service(ctx, contract.ServiceState{
				Name:    AvahiServiceName,
				Enabled: rec.avahiPrevSvc.Enabled,
				Running: rec.avahiPrevSvc.Running,
			}); err != nil {
				return fmt.Errorf("revert %s: restore service %s: %w", u.ID(), AvahiServiceName, err)
			}
		case string(StateKeyAppFirewallMDNS):
			if rec == nil || rec.appfwSnap == nil {
				return fmt.Errorf("revert %s: %w: Application Firewall snapshot for run %s", u.ID(), ErrBackupMissing, r.RunID)
			}
			if err := u.host.AppFirewallProvider().Restore(ctx, *rec.appfwSnap); err != nil {
				return fmt.Errorf("revert %s: restore Application Firewall: %w", u.ID(), err)
			}
		}
	}
	return nil
}

// Status reports whether the live host matches the default firewall.mdns setting.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	meshIfaces, err := u.host.MeshInterfaces(ctx)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	cfg, err := ParseConfig(nil, meshIfaces)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	rep, err := CheckDoctor(ctx, u.host, cfg)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	drift := make([]string, 0, len(rep.Findings))
	for _, f := range rep.Findings {
		drift = append(drift, f.Message)
	}
	return contract.Status{
		Unit:    u.ID(),
		Applied: rep.OK(),
		Drift:   drift,
	}, nil
}

func (u *Unit) build(ctx context.Context, in contract.Inputs) (*build, error) {
	osName := in.Platform.OS
	if osName == "" {
		osName = u.host.OS()
	}
	if osName != osLinux && osName != osMacOS {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedOS, osName)
	}
	if hostOS := u.host.OS(); hostOS != "" && hostOS != osName {
		return nil, fmt.Errorf("%w: plan OS %q does not match host OS %q", ErrUnsupportedOS, osName, hostOS)
	}

	preset, err := PresetDefaults()
	if err != nil {
		return nil, err
	}
	meshIfaces, err := u.host.MeshInterfaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("read mesh interfaces: %w", err)
	}
	cfg, err := ParseConfig(in.Config, meshIfaces)
	if err != nil {
		return nil, err
	}

	b := &build{
		os:         osName,
		cfg:        cfg,
		preset:     preset,
		deniedMesh: slices.Clone(cfg.MeshInterfaces),
	}

	if cfg.Mode == MDNSOff {
		b.notes = append(b.notes, preset.StopsWorking)
	}
	if len(b.deniedMesh) > 0 {
		b.notes = append(b.notes, fmt.Sprintf("mDNS (5353/udp) stays off on mesh-VPN interface(s): %s", strings.Join(b.deniedMesh, ", ")))
	}

	switch osName {
	case osLinux:
		if err := u.buildLinux(ctx, b); err != nil {
			return nil, err
		}
	case osMacOS:
		if err := u.buildMacOS(b); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func (u *Unit) buildLinux(ctx context.Context, b *build) error {
	lanIfaces, err := u.host.LANInterfaces(ctx)
	if err != nil {
		return fmt.Errorf("read LAN interfaces: %w", err)
	}
	meshSet := map[string]bool{}
	for _, m := range b.deniedMesh {
		meshSet[m] = true
	}

	switch b.cfg.Mode {
	case MDNSOff:
		b.allowIfaces = nil
		b.avahiWantSvc = ServiceStatus{Enabled: false, Running: false}
		b.notes = append(b.notes, "avahi-daemon will be stopped and disabled; no kit UFW rule allows 5353/udp")
	case MDNSOn:
		b.allowIfaces = filterOutMesh(lanIfaces, meshSet)
		b.avahiWantSvc = ServiceStatus{Enabled: true, Running: true}
	case MDNSOnInterfaces:
		b.allowIfaces = slices.Clone(b.cfg.Interfaces)
		b.avahiWantSvc = ServiceStatus{Enabled: true, Running: true}
		staysOff := diffStrings(filterOutMesh(lanIfaces, meshSet), b.allowIfaces)
		if len(staysOff) > 0 {
			b.notes = append(b.notes, fmt.Sprintf("mDNS stays off on unlisted LAN interface(s): %s", strings.Join(staysOff, ", ")))
		}
	}

	ufwState, err := EncodeUFWState(UFWState{
		AllowedInterfaces:    b.allowIfaces,
		DeniedMeshInterfaces: b.deniedMesh,
	})
	if err != nil {
		return err
	}
	b.ufwWant = ufwState

	cur, err := u.host.ReadFile(ctx, AvahiConfigPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", AvahiConfigPath, err)
	}
	switch {
	case !cur.Exists:
		ok, err := u.host.DirExists(ctx, filepath.Dir(AvahiConfigPath))
		if err != nil {
			return fmt.Errorf("check %s: %w", filepath.Dir(AvahiConfigPath), err)
		}
		if !ok {
			b.blocked = append(b.blocked, fmt.Sprintf("%s: folder %s is missing; install avahi through the packages unit first", AvahiConfigPath, filepath.Dir(AvahiConfigPath)))
			return nil
		}
		b.avahiBytes = RenderAvahiConfig(nil, b.allowIfaces, b.deniedMesh)
		b.avahiAction = contract.ActionCreate
		b.avahiPerm = avahiFilePerm
	case cur.Symlink || !cur.Regular:
		b.blocked = append(b.blocked, fmt.Sprintf("%s is a symlink or not a regular file; review it by hand", AvahiConfigPath))
	default:
		b.avahiBytes = RenderAvahiConfig(cur.Data, b.allowIfaces, b.deniedMesh)
		b.avahiBefore = digestBytes(cur.Data)
		b.avahiPerm = cur.Mode
		if b.avahiPerm == 0 {
			b.avahiPerm = avahiFilePerm
		}
		if bytes.Equal(cur.Data, b.avahiBytes) {
			b.avahiAction = contract.ActionNone
		} else {
			b.avahiAction = contract.ActionReplace
		}
	}
	return nil
}

func (u *Unit) buildMacOS(b *build) error {
	want := desiredAppFirewallState(b.cfg.Mode)
	st, err := EncodeAppFirewallState(want)
	if err != nil {
		return err
	}
	b.appfwWant = st
	b.gaps = append(b.gaps,
		"macOS cannot turn off mDNSResponder without breaking the system; Application Firewall stealth mode and incoming Bonjour blocking are used instead (pf is never touched).",
	)
	if b.cfg.Mode == MDNSOnInterfaces {
		b.gaps = append(b.gaps,
			"macOS Application Firewall cannot limit mDNS to chosen interfaces, so firewall.mdns=on-interfaces behaves as on.",
		)
	}
	return nil
}

func (u *Unit) requireDeadMan(ctx context.Context) error {
	gate := u.host.DeadMan()
	if gate == nil {
		return nil
	}
	armed, err := gate.IsArmed(ctx)
	if err != nil {
		return fmt.Errorf("check dead-man timer: %w", err)
	}
	if !armed {
		return ErrDeadManNotArmed
	}
	return nil
}

func (u *Unit) lookup(id contract.PlanID) (*build, error) {
	u.mu.Lock()
	b, ok := u.planned[id]
	u.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownPlan, id)
	}
	return b, nil
}

func digestBytes(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func planDigest(p contract.Plan) (contract.Digest, error) {
	type canonical struct {
		Unit        contract.UnitID      `json:"unit"`
		Changes     []contract.Change    `json:"changes"`
		NonDefaults []contract.ConfigKey `json:"non_defaults"`
		BlockedBy   []string             `json:"blocked_by"`
		CannotUndo  []string             `json:"cannot_undo"`
	}
	b, err := json.Marshal(canonical{
		Unit:        p.Unit,
		Changes:     p.Changes,
		NonDefaults: p.NonDefaults,
		BlockedBy:   p.BlockedBy,
		CannotUndo:  p.CannotUndo,
	})
	if err != nil {
		return "", fmt.Errorf("marshal canonical plan: %w", err)
	}
	return digestBytes(b), nil
}
