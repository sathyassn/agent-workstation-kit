package firewall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/gowebpki/jcs"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Check names emitted by Verify and Audit.
const (
	CheckMDNSApproved     contract.CheckName = "firewall.mdns.approved"
	CheckUFWRules         contract.CheckName = "firewall.ufw.mdns"
	CheckAvahiConfig      contract.CheckName = "firewall.avahi.config"
	CheckAvahiDaemon      contract.CheckName = "firewall.avahi.daemon"
	CheckLANDrift         contract.CheckName = "firewall.mdns.lan_drift"
	CheckAppFirewallState contract.CheckName = "firewall.app_firewall.mdns"
)

// ErrUnsupportedPlatform is returned when the firewall unit is run on an OS
// other than linux or macos.
var ErrUnsupportedPlatform = errors.New("unsupported firewall platform")

// ErrNoRevertSnapshot is returned when Revert is called without a captured
// pre-apply snapshot for the receipt.
var ErrNoRevertSnapshot = errors.New("no pre-apply snapshot recorded for firewall revert")

// ErrPlanDrift is returned when live host state changed between Plan and Apply
// so the approved plan digest no longer matches what Apply would write.
var ErrPlanDrift = errors.New("firewall apply refused: live LAN interfaces changed since plan was approved")

// DefaultStateDir is the default directory (resolved under Options.Root when
// set) where persisted revert snapshots and applied-run metadata are stored.
const DefaultStateDir = "/var/lib/agent-workstation-kit/firewall"

const (
	stateDirPerm  = 0o700
	stateFilePerm = 0o600
)

// Options configure a firewall Unit.
type Options struct {
	// Platform selects PlatformLinux or PlatformMacOS.
	Platform string
	// Root moves /etc/avahi/avahi-daemon.conf (and default StateDir) under a
	// test root when non-empty.
	Root string
	// StateDir overrides where revert snapshots are persisted on disk so Revert
	// works across process restarts. When empty, DefaultStateDir (under Root if
	// set) is used.
	StateDir string
	// FileOwner sets the owner written to /etc/avahi/avahi-daemon.conf.
	FileOwner contract.Owner
	// Guard enforces EPC-015 approval, recovery and dead-man rules before Apply
	// and Revert.
	Guard MutationGuard
	// UFW manages Linux UFW rules.
	UFW *UFWProvider
	// AvahiService manages Linux avahi-daemon via systemctl.
	AvahiService *AvahiServiceProvider
	// Interfaces enumerates Linux network interfaces.
	Interfaces InterfaceLister
	// AppFirewall manages macOS Application Firewall via socketfilterfw.
	AppFirewall *AppFirewallProvider
}

type plannedRun struct {
	Config       ResolvedConfig `json:"config"`
	TargetIfaces []string       `json:"target_ifaces,omitempty"`
	Details      PlanDetails    `json:"details"`
}

type revertSnapshot struct {
	PlanDigest   contract.Digest    `json:"plan_digest"`
	AvahiExisted bool               `json:"avahi_existed,omitempty"`
	AvahiContent []byte             `json:"avahi_content,omitempty"`
	AvahiPerm    fs.FileMode        `json:"avahi_perm,omitempty"`
	UFWSnap      *contract.Snapshot `json:"ufw_snap,omitempty"`
	ServiceSnap  *contract.Snapshot `json:"service_snap,omitempty"`
	AppFWSnap    *contract.Snapshot `json:"app_fw_snap,omitempty"`
}

// Unit implements contract.Unit for the firewall unit's mDNS setting on Linux
// and macOS.
type Unit struct {
	opts Options

	mu          sync.Mutex
	plansByHash map[contract.Digest]plannedRun
	snapshots   map[contract.Digest]revertSnapshot
	lastApplied *plannedRun
	lastReceipt *contract.Receipt
}

var _ contract.Unit = (*Unit)(nil)

// New returns a firewall Unit configured with opts.
func New(opts Options) *Unit {
	if opts.Interfaces == nil {
		opts.Interfaces = OSInterfaceLister{}
	}
	return &Unit{
		opts:        opts,
		plansByHash: make(map[contract.Digest]plannedRun),
		snapshots:   make(map[contract.Digest]revertSnapshot),
	}
}

// SetGuard updates the EPC-015 MutationGuard (for example after the operator
// approves a plan digest and arms the dead-man timer).
func (u *Unit) SetGuard(g MutationGuard) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.opts.Guard = g
}

func (u *Unit) guard() MutationGuard {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.opts.Guard
}

// ID returns contract.UnitFirewall.
func (*Unit) ID() contract.UnitID { return contract.UnitFirewall }

// Describe declares the exact paths and state keys the firewall unit touches.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe firewall: %w", err)
	}
	desc := contract.Description{
		Unit:      contract.UnitFirewall,
		Scope:     contract.ScopeRoot,
		DependsOn: []contract.UnitID{contract.UnitPackages},
	}
	switch u.opts.Platform {
	case PlatformLinux:
		desc.OwnedPaths = []string{AvahiConfigPath}
		desc.OwnedStateKeys = []contract.StateKey{StateKeyUFWMDNS, StateKeyAvahiService}
	case PlatformMacOS:
		desc.OwnedStateKeys = []contract.StateKey{StateKeyAppFirewallMDNS}
	default:
		return contract.Description{}, fmt.Errorf("%w: %q", ErrUnsupportedPlatform, u.opts.Platform)
	}
	return desc, nil
}

// ExplainPlan computes the PlanDetails for inputs without mutating the host.
func (u *Unit) ExplainPlan(ctx context.Context, in contract.Inputs) (PlanDetails, error) {
	_, details, err := u.buildPlan(ctx, in)
	return details, err
}

// Plan validates inputs, resolves the preset default and computes a
// deterministic contract.Plan.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	p, _, err := u.buildPlan(ctx, in)
	return p, err
}

func (u *Unit) buildPlan(ctx context.Context, in contract.Inputs) (contract.Plan, PlanDetails, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, PlanDetails{}, fmt.Errorf("plan firewall: %w", err)
	}
	cfg, err := ResolveConfig(in)
	if err != nil {
		return contract.Plan{}, PlanDetails{}, err
	}

	var (
		targetIfaces []string
		allLAN       []string
		changes      []contract.Change
		bonServices  []string
	)

	switch u.opts.Platform {
	case PlatformLinux:
		ifaces, listErr := u.opts.Interfaces.ListInterfaces(ctx)
		if listErr != nil {
			return contract.Plan{}, PlanDetails{}, fmt.Errorf("list interfaces for firewall plan: %w", listErr)
		}
		allLAN = FilterLANInterfaces(ifaces, cfg.MeshInterface)
		switch cfg.Mode {
		case MDNSOff:
			targetIfaces = nil
		case MDNSOn:
			targetIfaces = allLAN
		case MDNSOnInterfaces:
			targetIfaces = slices.Clone(cfg.Interfaces)
		}

		ufwWant, marshalErr := json.Marshal(UFWMDNSState{
			Interfaces:    targetIfaces,
			MeshInterface: cfg.MeshInterface,
		})
		if marshalErr != nil {
			return contract.Plan{}, PlanDetails{}, fmt.Errorf("encode ufw plan: %w", marshalErr)
		}
		changes = append(changes, contract.Change{
			Target: string(contract.ProviderUFW) + ":" + string(StateKeyUFWMDNS),
			Action: contract.ActionSet,
			After:  digestBytes(ufwWant),
			Risk:   contract.RiskHigh,
		})

		existingAvahi, avahiExists, readErr := u.readAvahiFile()
		if readErr != nil {
			return contract.Plan{}, PlanDetails{}, readErr
		}
		rendered := RenderAvahiConfig(existingAvahi, targetIfaces, cfg.MeshInterface)
		avahiAction := contract.ActionReplace
		var beforeDigest contract.Digest
		if !avahiExists {
			avahiAction = contract.ActionCreate
		} else {
			beforeDigest = digestBytes(existingAvahi)
		}
		changes = append(changes, contract.Change{
			Target: AvahiConfigPath,
			Action: avahiAction,
			Before: beforeDigest,
			After:  digestBytes(rendered),
			Risk:   contract.RiskMedium,
		})

		svcWant, svcErr := json.Marshal(AvahiDaemonState{
			Enabled: cfg.Mode != MDNSOff,
			Active:  cfg.Mode != MDNSOff,
		})
		if svcErr != nil {
			return contract.Plan{}, PlanDetails{}, fmt.Errorf("encode avahi service plan: %w", svcErr)
		}
		changes = append(changes, contract.Change{
			Target: string(contract.ProviderUnitMasks) + ":" + string(StateKeyAvahiService),
			Action: contract.ActionSet,
			After:  digestBytes(svcWant),
			Risk:   contract.RiskMedium,
		})

	case PlatformMacOS:
		if u.opts.AppFirewall != nil {
			bonServices = u.opts.AppFirewall.Services()
		} else {
			bonServices = DefaultBonjourServices()
		}
		fwWant, marshalErr := json.Marshal(AppFirewallMDNSState{
			StealthMode:  cfg.Mode == MDNSOff,
			BlockBonjour: cfg.Mode == MDNSOff,
			Services:     bonServices,
		})
		if marshalErr != nil {
			return contract.Plan{}, PlanDetails{}, fmt.Errorf("encode app-firewall plan: %w", marshalErr)
		}
		changes = append(changes, contract.Change{
			Target: string(contract.ProviderAppFirewall) + ":" + string(StateKeyAppFirewallMDNS),
			Action: contract.ActionSet,
			After:  digestBytes(fwWant),
			Risk:   contract.RiskHigh,
		})

	default:
		return contract.Plan{}, PlanDetails{}, fmt.Errorf("%w: %q", ErrUnsupportedPlatform, u.opts.Platform)
	}

	details := BuildPlanDetails(u.opts.Platform, cfg, targetIfaces, allLAN, bonServices)

	var nonDefaults []contract.ConfigKey
	if !cfg.FromDefault && cfg.Mode != cfg.Default.Mode {
		nonDefaults = append(nonDefaults, ConfigKeyMDNS)
	}
	if len(cfg.Interfaces) > 0 {
		nonDefaults = append(nonDefaults, ConfigKeyMDNSInterfaces)
	}

	idSeed, err := json.Marshal(struct {
		Platform string            `json:"platform"`
		Changes  []contract.Change `json:"changes"`
		Preview  string            `json:"preview"`
	}{
		Platform: u.opts.Platform,
		Changes:  changes,
		Preview:  FormatPreview(details),
	})
	if err != nil {
		return contract.Plan{}, PlanDetails{}, fmt.Errorf("encode firewall plan id: %w", err)
	}
	idHash := digestBytes(idSeed)

	plan := contract.Plan{
		ID:          contract.PlanID("firewall-" + string(idHash)[:12]),
		Unit:        contract.UnitFirewall,
		Changes:     changes,
		NonDefaults: nonDefaults,
	}
	planDigest, err := canonicalPlanDigest(plan)
	if err != nil {
		return contract.Plan{}, PlanDetails{}, fmt.Errorf("compute firewall plan digest: %w", err)
	}
	plan.Digest = planDigest

	u.mu.Lock()
	pr := plannedRun{
		Config:       cfg,
		TargetIfaces: targetIfaces,
		Details:      details,
	}
	u.plansByHash[planDigest] = pr
	u.mu.Unlock()

	return plan, details, nil
}

func canonicalPlanDigest(p contract.Plan) (contract.Digest, error) {
	changes := p.Changes
	if changes == nil {
		changes = []contract.Change{}
	}
	nonDefaults := p.NonDefaults
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}
	blockedBy := p.BlockedBy
	if blockedBy == nil {
		blockedBy = []string{}
	}
	cannotUndo := p.CannotUndo
	if cannotUndo == nil {
		cannotUndo = []string{}
	}
	raw, err := json.Marshal(struct {
		ID          contract.PlanID      `json:"id"`
		Unit        contract.UnitID      `json:"unit"`
		Changes     []contract.Change    `json:"changes"`
		NonDefaults []contract.ConfigKey `json:"non_defaults"`
		BlockedBy   []string             `json:"blocked_by"`
		CannotUndo  []string             `json:"cannot_undo"`
		Outcome     *contract.Outcome    `json:"outcome"`
	}{
		ID:          p.ID,
		Unit:        p.Unit,
		Changes:     changes,
		NonDefaults: nonDefaults,
		BlockedBy:   blockedBy,
		CannotUndo:  cannotUndo,
		Outcome:     p.Outcome,
	})
	if err != nil {
		return "", fmt.Errorf("marshal canonical plan: %w", err)
	}
	canonical, err := jcs.Transform(raw)
	if err != nil {
		return "", fmt.Errorf("canonicalise plan json: %w", err)
	}
	return digestBytes(canonical), nil
}

func (u *Unit) lookupPlanByDigest(d contract.Digest) (plannedRun, bool) {
	u.mu.Lock()
	pr, ok := u.plansByHash[d]
	u.mu.Unlock()
	if ok {
		return pr, true
	}
	persisted, err := u.loadAppliedRun(d)
	if err == nil {
		return persisted, true
	}
	return plannedRun{}, false
}

// Apply enforces EPC-015 guard rules, binds p.Digest strictly to the cached
// plan action, captures a durable pre-apply snapshot for cross-process revert,
// and applies the planned mDNS firewall configuration through tx.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply firewall: %w", err)
	}
	if err := u.guard().Check(p.Digest); err != nil {
		return err
	}

	u.mu.Lock()
	pr, ok := u.plansByHash[p.Digest]
	u.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: plan digest %q was not produced by Plan", ErrApprovalRequired, p.Digest)
	}

	switch u.opts.Platform {
	case PlatformLinux:
		return u.applyLinux(ctx, tx, p, pr)
	case PlatformMacOS:
		return u.applyMacOS(ctx, tx, p, pr)
	default:
		return fmt.Errorf("%w: %q", ErrUnsupportedPlatform, u.opts.Platform)
	}
}

func (u *Unit) applyLinux(ctx context.Context, tx contract.Tx, p contract.Plan, pr plannedRun) error {
	if u.opts.UFW == nil || u.opts.AvahiService == nil {
		return fmt.Errorf("%w: linux firewall providers not configured", ErrToolCommandFailed)
	}

	// For mdns=on, re-discover live LAN interfaces at apply time and fail closed
	// if they differ from the approved preview so Apply never writes rules or
	// avahi config that were not covered by the approved plan digest.
	targetIfaces := slices.Clone(pr.TargetIfaces)
	if pr.Config.Mode == MDNSOn {
		liveIfaces, err := u.opts.Interfaces.ListInterfaces(ctx)
		if err != nil {
			return fmt.Errorf("list live interfaces at apply: %w", err)
		}
		liveLAN := FilterLANInterfaces(liveIfaces, pr.Config.MeshInterface)
		if !slices.Equal(liveLAN, targetIfaces) {
			return fmt.Errorf("%w: live LAN interfaces %v differ from approved plan %v; re-plan and re-approve",
				ErrPlanDrift, liveLAN, targetIfaces)
		}
	}

	ufwSnap, err := u.opts.UFW.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("snapshot ufw before apply: %w", err)
	}
	svcSnap, err := u.opts.AvahiService.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("snapshot avahi-daemon before apply: %w", err)
	}
	avahiOrig, avahiExisted, avahiPerm, err := u.readAvahiFileWithPerm()
	if err != nil {
		return err
	}

	snap := revertSnapshot{
		PlanDigest:   p.Digest,
		AvahiExisted: avahiExisted,
		AvahiContent: avahiOrig,
		AvahiPerm:    avahiPerm,
		UFWSnap:      &ufwSnap,
		ServiceSnap:  &svcSnap,
	}
	if err := u.saveRevertSnapshot(snap); err != nil {
		return fmt.Errorf("persist linux revert snapshot: %w", err)
	}

	ufwPayload, err := json.Marshal(UFWMDNSState{
		Interfaces:    targetIfaces,
		MeshInterface: pr.Config.MeshInterface,
	})
	if err != nil {
		return fmt.Errorf("encode ufw state: %w", err)
	}
	if err := tx.SetState(ctx, u.opts.UFW, StateKeyUFWMDNS, contract.State{Value: string(ufwPayload)}); err != nil {
		return fmt.Errorf("apply ufw mdns state: %w", err)
	}

	rendered := RenderAvahiConfig(avahiOrig, targetIfaces, pr.Config.MeshInterface)
	if err := tx.WriteFile(ctx, AvahiConfigPath, rendered, avahiDaemonConfigPerm, u.opts.FileOwner); err != nil {
		return fmt.Errorf("write avahi config: %w", err)
	}

	svcPayload, err := json.Marshal(AvahiDaemonState{
		Enabled: pr.Config.Mode != MDNSOff,
		Active:  pr.Config.Mode != MDNSOff,
	})
	if err != nil {
		return fmt.Errorf("encode avahi service state: %w", err)
	}
	if err := tx.SetState(ctx, u.opts.AvahiService, StateKeyAvahiService, contract.State{Value: string(svcPayload)}); err != nil {
		return fmt.Errorf("apply avahi-daemon state: %w", err)
	}

	applied := plannedRun{
		Config:       pr.Config,
		TargetIfaces: targetIfaces,
		Details:      pr.Details,
	}
	if err := u.saveAppliedRun(p.Digest, applied); err != nil {
		return fmt.Errorf("persist applied run state: %w", err)
	}

	u.mu.Lock()
	u.snapshots[p.Digest] = snap
	u.plansByHash[p.Digest] = applied
	u.lastApplied = &applied
	u.mu.Unlock()
	return nil
}

func (u *Unit) applyMacOS(ctx context.Context, tx contract.Tx, p contract.Plan, pr plannedRun) error {
	if u.opts.AppFirewall == nil {
		return fmt.Errorf("%w: macos app-firewall provider not configured", ErrToolCommandFailed)
	}
	fwSnap, err := u.opts.AppFirewall.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("snapshot app-firewall before apply: %w", err)
	}

	snap := revertSnapshot{
		PlanDigest: p.Digest,
		AppFWSnap:  &fwSnap,
	}
	if err := u.saveRevertSnapshot(snap); err != nil {
		return fmt.Errorf("persist macos revert snapshot: %w", err)
	}

	payload, err := json.Marshal(AppFirewallMDNSState{
		StealthMode:  pr.Config.Mode == MDNSOff,
		BlockBonjour: pr.Config.Mode == MDNSOff,
		Services:     u.opts.AppFirewall.Services(),
	})
	if err != nil {
		return fmt.Errorf("encode app-firewall state: %w", err)
	}
	if err := tx.SetState(ctx, u.opts.AppFirewall, StateKeyAppFirewallMDNS, contract.State{Value: string(payload)}); err != nil {
		return fmt.Errorf("apply app-firewall mdns state: %w", err)
	}

	applied := pr
	if err := u.saveAppliedRun(p.Digest, applied); err != nil {
		return fmt.Errorf("persist applied run state: %w", err)
	}

	u.mu.Lock()
	u.snapshots[p.Digest] = snap
	u.lastApplied = &applied
	u.mu.Unlock()
	return nil
}

// Verify reads live host state (UFW rules, avahi config, avahi-daemon state and
// live LAN interfaces on Linux; Application Firewall state on macOS) and checks
// it against the planned mDNS configuration.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify firewall: %w", err)
	}
	pr, ok := u.lookupPlanByDigest(p.Digest)
	if !ok {
		return contract.Result{Unit: contract.UnitFirewall, Outcome: contract.OutcomeFailed},
			fmt.Errorf("%w: plan digest %q not found", ErrApprovalRequired, p.Digest)
	}
	return u.checkLive(ctx, pr.Config, pr.TargetIfaces)
}

// Audit runs the doctor and host-audit check for the configured mDNS value,
// reporting the configured value as approved when live state matches and
// failing on any unexplained 5353/udp rule or configuration drift.
func (u *Unit) Audit(ctx context.Context, in contract.Inputs) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("audit firewall: %w", err)
	}
	cfg, err := ResolveConfig(in)
	if err != nil {
		return contract.Result{Unit: contract.UnitFirewall, Outcome: contract.OutcomeFailed}, err
	}
	var expectedIfaces []string
	if u.opts.Platform == PlatformLinux {
		switch cfg.Mode {
		case MDNSOn:
			ifaces, listErr := u.opts.Interfaces.ListInterfaces(ctx)
			if listErr != nil {
				return contract.Result{}, fmt.Errorf("list interfaces for firewall audit: %w", listErr)
			}
			expectedIfaces = FilterLANInterfaces(ifaces, cfg.MeshInterface)
		case MDNSOnInterfaces:
			expectedIfaces = slices.Clone(cfg.Interfaces)
		}
	}
	return u.checkLive(ctx, cfg, expectedIfaces)
}

func (u *Unit) checkLive(ctx context.Context, cfg ResolvedConfig, appliedIfaces []string) (contract.Result, error) {
	switch u.opts.Platform {
	case PlatformLinux:
		return u.checkLiveLinux(ctx, cfg, appliedIfaces)
	case PlatformMacOS:
		return u.checkLiveMacOS(ctx, cfg)
	default:
		return contract.Result{}, fmt.Errorf("%w: %q", ErrUnsupportedPlatform, u.opts.Platform)
	}
}

func (u *Unit) checkLiveLinux(ctx context.Context, cfg ResolvedConfig, appliedIfaces []string) (contract.Result, error) {
	if u.opts.UFW == nil || u.opts.AvahiService == nil {
		return contract.Result{}, fmt.Errorf("%w: linux firewall providers not configured", ErrToolCommandFailed)
	}
	var checks []contract.CheckResult
	allOK := true
	hasDrift := false

	liveIfaces, err := u.opts.Interfaces.ListInterfaces(ctx)
	if err != nil {
		return contract.Result{}, fmt.Errorf("list live interfaces: %w", err)
	}
	liveLAN := FilterLANInterfaces(liveIfaces, cfg.MeshInterface)

	expectedIfaces := slices.Clone(appliedIfaces)
	if cfg.Mode == MDNSOn {
		expectedIfaces = liveLAN
	}
	expectedSet := make(map[string]bool, len(expectedIfaces))
	for _, ifc := range expectedIfaces {
		expectedSet[ifc] = true
	}

	// 1. Live UFW rules check.
	rules, err := u.opts.UFW.ListRules(ctx)
	if err != nil {
		return contract.Result{}, err
	}
	ufwOK := true
	var ufwProblems []string
	allowedLive := make(map[string]bool)
	for _, r := range rules {
		if !r.IsMDNSAllowRule() {
			continue
		}
		switch {
		case r.Interface == "":
			ufwOK = false
			ufwProblems = append(ufwProblems, "unexplained 5353/udp allow rule on any interface: "+r.Raw)
		case IsMeshInterface(r.Interface, cfg.MeshInterface):
			ufwOK = false
			ufwProblems = append(ufwProblems, "forbidden 5353/udp rule on mesh-VPN interface "+r.Interface+": "+r.Raw)
		case !expectedSet[r.Interface]:
			ufwOK = false
			ufwProblems = append(ufwProblems, "unexplained 5353/udp rule on interface "+r.Interface+": "+r.Raw)
		default:
			allowedLive[r.Interface] = true
		}
	}
	for _, ifc := range expectedIfaces {
		if !allowedLive[ifc] {
			ufwOK = false
			ufwProblems = append(ufwProblems, "missing 5353/udp allow rule on "+ifc)
		}
	}
	if !ufwOK {
		allOK = false
		checks = append(checks, contract.CheckResult{
			Name:   CheckUFWRules,
			OK:     false,
			Detail: strings.Join(ufwProblems, "; "),
		})
	} else {
		checks = append(checks, contract.CheckResult{
			Name:   CheckUFWRules,
			OK:     true,
			Detail: fmt.Sprintf("UFW 5353/udp rules match firewall.mdns=%s", cfg.Mode),
		})
	}

	// 2. Live avahi-daemon.conf check.
	avahiData, avahiExists, err := u.readAvahiFile()
	if err != nil {
		return contract.Result{}, err
	}
	avahiOK := true
	var avahiProblems []string
	if !avahiExists {
		avahiOK = false
		avahiProblems = append(avahiProblems, AvahiConfigPath+" is missing")
	} else {
		parsed := ParseAvahiConfig(avahiData)
		if !parsed.HasPublishWks || parsed.PublishWorkstation != avahiValueNo {
			avahiOK = false
			avahiProblems = append(avahiProblems, "publish-workstation=no is not set")
		}
		for _, a := range parsed.AllowInterfaces {
			if IsMeshInterface(a, cfg.MeshInterface) {
				avahiOK = false
				avahiProblems = append(avahiProblems, "mesh-VPN interface "+a+" present in avahi allow-interfaces")
			}
		}
		if cfg.Mode == MDNSOff {
			if len(parsed.AllowInterfaces) > 0 {
				avahiOK = false
				avahiProblems = append(avahiProblems, "avahi allow-interfaces must be empty when firewall.mdns=off")
			}
		} else {
			got := slices.Clone(parsed.AllowInterfaces)
			slices.Sort(got)
			want := slices.Clone(expectedIfaces)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				avahiOK = false
				avahiProblems = append(avahiProblems,
					fmt.Sprintf("avahi allow-interfaces=%v does not match expected %v", got, want))
			}
		}
	}
	if !avahiOK {
		allOK = false
		checks = append(checks, contract.CheckResult{
			Name:   CheckAvahiConfig,
			OK:     false,
			Detail: strings.Join(avahiProblems, "; "),
		})
	} else {
		checks = append(checks, contract.CheckResult{
			Name:   CheckAvahiConfig,
			OK:     true,
			Detail: AvahiConfigPath + " matches firewall.mdns=" + string(cfg.Mode),
		})
	}

	// 3. Live avahi-daemon systemd state check.
	svcState, err := u.opts.AvahiService.ReadState(ctx)
	if err != nil {
		return contract.Result{}, err
	}
	wantRunning := cfg.Mode != MDNSOff
	if svcState.Enabled != wantRunning || svcState.Active != wantRunning {
		allOK = false
		checks = append(checks, contract.CheckResult{
			Name: CheckAvahiDaemon,
			OK:   false,
			Detail: fmt.Sprintf("avahi-daemon enabled=%t active=%t, want enabled=%t active=%t",
				svcState.Enabled, svcState.Active, wantRunning, wantRunning),
		})
	} else {
		checks = append(checks, contract.CheckResult{
			Name:   CheckAvahiDaemon,
			OK:     true,
			Detail: fmt.Sprintf("avahi-daemon enabled=%t active=%t", svcState.Enabled, svcState.Active),
		})
	}

	// 4. Drift check for a LAN interface added after apply in mdns=on mode.
	if cfg.Mode == MDNSOn {
		appliedSet := make(map[string]bool, len(appliedIfaces))
		for _, ifc := range appliedIfaces {
			appliedSet[ifc] = true
		}
		var added []string
		for _, ifc := range liveLAN {
			if !appliedSet[ifc] {
				added = append(added, ifc)
			}
		}
		if len(added) > 0 {
			hasDrift = true
			allOK = false
			checks = append(checks, contract.CheckResult{
				Name:   CheckLANDrift,
				OK:     false,
				Detail: fmt.Sprintf("drift: LAN interface(s) added after apply: %s", strings.Join(added, ", ")),
			})
		}
	}

	// 5. Summary approval check for doctor and host audit.
	if allOK {
		detail := fmt.Sprintf("approved: firewall.mdns=%s", cfg.Mode)
		if len(expectedIfaces) > 0 {
			detail += fmt.Sprintf(" (%s)", strings.Join(expectedIfaces, ","))
		}
		checks = append(checks, contract.CheckResult{
			Name:   CheckMDNSApproved,
			OK:     true,
			Detail: detail,
		})
		return contract.Result{
			Unit:    contract.UnitFirewall,
			Outcome: contract.OutcomeVerified,
			Checks:  checks,
		}, nil
	}

	outcome := contract.OutcomeFailed
	if hasDrift {
		outcome = contract.OutcomeStale
	}
	checks = append(checks, contract.CheckResult{
		Name:   CheckMDNSApproved,
		OK:     false,
		Detail: fmt.Sprintf("firewall.mdns=%s live state does not match configured setting", cfg.Mode),
	})
	return contract.Result{
		Unit:    contract.UnitFirewall,
		Outcome: outcome,
		Checks:  checks,
	}, nil
}

func (u *Unit) checkLiveMacOS(ctx context.Context, cfg ResolvedConfig) (contract.Result, error) {
	if u.opts.AppFirewall == nil {
		return contract.Result{}, fmt.Errorf("%w: macos app-firewall provider not configured", ErrToolCommandFailed)
	}
	st, err := u.opts.AppFirewall.ReadState(ctx)
	if err != nil {
		return contract.Result{}, err
	}
	wantStealth := cfg.Mode == MDNSOff
	wantRule := appRuleAllow
	if cfg.Mode == MDNSOff {
		wantRule = appRuleBlock
	}

	var problems []string
	if !st.GlobalEnabled {
		problems = append(problems, "Application Firewall global state is disabled")
	}
	if st.StealthMode != wantStealth {
		problems = append(problems, fmt.Sprintf("stealth mode is %t, want %t", st.StealthMode, wantStealth))
	}
	for _, svc := range u.opts.AppFirewall.Services() {
		got := st.Apps[svc]
		if got != wantRule {
			problems = append(problems, fmt.Sprintf("service %s rule is %q, want %q", svc, got, wantRule))
		}
	}

	if len(problems) == 0 {
		return contract.Result{
			Unit:    contract.UnitFirewall,
			Outcome: contract.OutcomeVerified,
			Checks: []contract.CheckResult{
				{
					Name:   CheckAppFirewallState,
					OK:     true,
					Detail: fmt.Sprintf("Application Firewall matches firewall.mdns=%s (stealth=%t)", cfg.Mode, wantStealth),
				},
				{
					Name:   CheckMDNSApproved,
					OK:     true,
					Detail: fmt.Sprintf("approved: firewall.mdns=%s (macOS Application Firewall)", cfg.Mode),
				},
			},
		}, nil
	}

	return contract.Result{
		Unit:    contract.UnitFirewall,
		Outcome: contract.OutcomeFailed,
		Checks: []contract.CheckResult{
			{
				Name:   CheckAppFirewallState,
				OK:     false,
				Detail: strings.Join(problems, "; "),
			},
			{
				Name:   CheckMDNSApproved,
				OK:     false,
				Detail: fmt.Sprintf("firewall.mdns=%s live macOS Application Firewall state does not match", cfg.Mode),
			},
		},
	}, nil
}

// Revert enforces EPC-015 guard rules and restores the exact pre-apply UFW
// rules, avahi-daemon.conf bytes and avahi-daemon state (Linux) or exact
// Application Firewall state (macOS).
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert firewall: %w", err)
	}
	if err := u.guard().Check(r.PlanDigest); err != nil {
		return err
	}

	u.mu.Lock()
	snap, ok := u.snapshots[r.PlanDigest]
	u.mu.Unlock()
	if !ok {
		loaded, loadErr := u.loadRevertSnapshot(r.PlanDigest)
		if loadErr != nil {
			return fmt.Errorf("%w: digest %q: %w", ErrNoRevertSnapshot, r.PlanDigest, loadErr)
		}
		snap = loaded
	}

	switch u.opts.Platform {
	case PlatformLinux:
		if snap.UFWSnap == nil || snap.ServiceSnap == nil {
			return fmt.Errorf("%w: incomplete linux snapshot", ErrNoRevertSnapshot)
		}
		if err := u.opts.UFW.Restore(ctx, *snap.UFWSnap); err != nil {
			return fmt.Errorf("revert ufw rules: %w", err)
		}
		if snap.AvahiExisted {
			if tx != nil {
				if err := tx.WriteFile(ctx, AvahiConfigPath, snap.AvahiContent, snap.AvahiPerm, u.opts.FileOwner); err != nil {
					return fmt.Errorf("revert avahi config: %w", err)
				}
			} else if err := u.writeAvahiDirect(snap.AvahiContent, snap.AvahiPerm); err != nil {
				return err
			}
		} else {
			if tx != nil {
				if err := tx.Remove(ctx, AvahiConfigPath); err != nil {
					return fmt.Errorf("remove avahi config on revert: %w", err)
				}
			} else if err := u.removeAvahiDirect(); err != nil {
				return err
			}
		}
		if err := u.opts.AvahiService.Restore(ctx, *snap.ServiceSnap); err != nil {
			return fmt.Errorf("revert avahi-daemon state: %w", err)
		}
	case PlatformMacOS:
		if snap.AppFWSnap == nil {
			return fmt.Errorf("%w: incomplete macos snapshot", ErrNoRevertSnapshot)
		}
		if err := u.opts.AppFirewall.Restore(ctx, *snap.AppFWSnap); err != nil {
			return fmt.Errorf("revert app-firewall state: %w", err)
		}
	default:
		return fmt.Errorf("%w: %q", ErrUnsupportedPlatform, u.opts.Platform)
	}

	if tx != nil {
		tx.Emit(contract.Event{
			Step: contract.StepRevert,
			Kind: contract.EventChange,
			Text: "reverted firewall mDNS configuration",
		})
	}
	return nil
}

// Status reports whether the firewall unit has been applied and lists any live
// drift against the last applied configuration.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("firewall status: %w", err)
	}
	u.mu.Lock()
	applied := u.lastApplied
	rec := u.lastReceipt
	u.mu.Unlock()

	st := contract.Status{
		Unit:        contract.UnitFirewall,
		Applied:     applied != nil,
		LastReceipt: rec,
	}
	if applied == nil {
		return st, nil
	}
	res, err := u.checkLive(ctx, applied.Config, applied.TargetIfaces)
	if err != nil {
		return contract.Status{}, err
	}
	for _, ch := range res.Checks {
		if !ch.OK {
			st.Drift = append(st.Drift, ch.Detail)
		}
	}
	return st, nil
}

func (u *Unit) stateDir() string {
	if u.opts.StateDir != "" {
		return u.opts.StateDir
	}
	if u.opts.Root != "" {
		return filepath.Join(u.opts.Root, strings.TrimPrefix(DefaultStateDir, "/"))
	}
	return DefaultStateDir
}

func (u *Unit) revertSnapshotPath(d contract.Digest) string {
	return filepath.Join(u.stateDir(), "revert-"+string(d)+".json")
}

func (u *Unit) appliedRunPath(d contract.Digest) string {
	return filepath.Join(u.stateDir(), "applied-"+string(d)+".json")
}

func writeJSONAtomic(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), stateDirPerm); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, stateFilePerm); err != nil {
		return fmt.Errorf("write temp %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}

func (u *Unit) saveRevertSnapshot(snap revertSnapshot) error {
	return writeJSONAtomic(u.revertSnapshotPath(snap.PlanDigest), snap)
}

func (u *Unit) loadRevertSnapshot(d contract.Digest) (revertSnapshot, error) {
	path := u.revertSnapshotPath(d)
	data, err := os.ReadFile(path) //nolint:gosec // controlled digest path under StateDir
	if err != nil {
		return revertSnapshot{}, fmt.Errorf("read revert snapshot %s: %w", path, err)
	}
	var snap revertSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return revertSnapshot{}, fmt.Errorf("decode revert snapshot %s: %w", path, err)
	}
	return snap, nil
}

func (u *Unit) saveAppliedRun(d contract.Digest, pr plannedRun) error {
	return writeJSONAtomic(u.appliedRunPath(d), pr)
}

func (u *Unit) loadAppliedRun(d contract.Digest) (plannedRun, error) {
	path := u.appliedRunPath(d)
	data, err := os.ReadFile(path) //nolint:gosec // controlled digest path under StateDir
	if err != nil {
		return plannedRun{}, fmt.Errorf("read applied run %s: %w", path, err)
	}
	var pr plannedRun
	if err := json.Unmarshal(data, &pr); err != nil {
		return plannedRun{}, fmt.Errorf("decode applied run %s: %w", path, err)
	}
	return pr, nil
}

func (u *Unit) avahiRealPath() string {
	if u.opts.Root == "" {
		return AvahiConfigPath
	}
	return filepath.Join(u.opts.Root, strings.TrimPrefix(AvahiConfigPath, "/"))
}

func (u *Unit) readAvahiFile() ([]byte, bool, error) {
	data, exists, _, err := u.readAvahiFileWithPerm()
	return data, exists, err
}

func (u *Unit) readAvahiFileWithPerm() ([]byte, bool, fs.FileMode, error) {
	p := u.avahiRealPath()
	info, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, avahiDaemonConfigPerm, nil
	}
	if err != nil {
		return nil, false, 0, fmt.Errorf("stat %s: %w", p, err)
	}
	data, err := os.ReadFile(p) //nolint:gosec // controlled path under optional test root
	if err != nil {
		return nil, false, 0, fmt.Errorf("read %s: %w", p, err)
	}
	return data, true, info.Mode().Perm(), nil
}

func (u *Unit) writeAvahiDirect(data []byte, perm fs.FileMode) error {
	p := u.avahiRealPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil { //nolint:gosec // system config dir
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	return nil
}

func (u *Unit) removeAvahiDirect() error {
	p := u.avahiRealPath()
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", p, err)
	}
	return nil
}

func digestBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}
