package firewall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// State keys owned by the firewall unit on Linux.
const (
	StateKeyUFWMDNS      contract.StateKey = "ufw.mdns"
	StateKeyAvahiService contract.StateKey = "unit-masks.avahi-daemon"
)

const (
	absUFWBin           = "/usr/sbin/ufw"
	absSystemctlBin     = "/usr/bin/systemctl"
	ufwMDNSComment      = "wskit:mdns"
	mdnsPort            = "5353"
	mdnsProto           = "udp"
	avahiServiceName    = "avahi-daemon"
	stateEnabled        = "enabled"
	stateEnabledRuntime = "enabled-runtime"
	stateDisabled       = "disabled"
	stateMasked         = "masked"
	stateMaskedRuntime  = "masked-runtime"
	stateStatic         = "static"
	stateIndirect       = "indirect"
	stateActive         = "active"
	ufwRulePrefix       = "ufw "
)

// ErrUnsupportedStateKey is returned when a StateProvider receives an unknown key.
var ErrUnsupportedStateKey = errors.New("unsupported firewall state key")

// ErrToolCommandFailed is returned when an underlying OS firewall or service
// command exits non-zero.
var ErrToolCommandFailed = errors.New("firewall command failed")

func minimalToolEnv() []string {
	return []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"}
}

// NetInterface describes a network interface discovered on the host.
type NetInterface struct {
	Name           string
	IsLoopback     bool
	IsPointToPoint bool
	IsUp           bool
}

// InterfaceLister discovers host network interfaces.
type InterfaceLister interface {
	ListInterfaces(ctx context.Context) ([]NetInterface, error)
}

// OSInterfaceLister reads live interfaces from net.Interfaces.
type OSInterfaceLister struct{}

// ListInterfaces enumerates the host's current network interfaces.
func (OSInterfaceLister) ListInterfaces(ctx context.Context) ([]NetInterface, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("list network interfaces: %w", err)
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list network interfaces: %w", err)
	}
	out := make([]NetInterface, 0, len(ifaces))
	for _, ifc := range ifaces {
		out = append(out, NetInterface{
			Name:           ifc.Name,
			IsLoopback:     ifc.Flags&net.FlagLoopback != 0,
			IsPointToPoint: ifc.Flags&net.FlagPointToPoint != 0,
			IsUp:           ifc.Flags&net.FlagUp != 0,
		})
	}
	return out, nil
}

// IsVirtualOrTunnelInterface reports whether name is a tunnel, container,
// bridge or other virtual non-LAN interface.
func IsVirtualOrTunnelInterface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{
		"wg", "tun", "tap", "utun", "docker", "veth", "br-", "virbr",
		"cni", "flannel", "podman", "cilium", "kube-", "dummy",
		"sit", "gre", "ip6tnl", "zt",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// FilterLANInterfaces returns sorted non-loopback, non-mesh, non-tunnel,
// non-virtual LAN interface names.
func FilterLANInterfaces(ifaces []NetInterface, meshInterface string) []string {
	var out []string
	for _, ifc := range ifaces {
		if ifc.IsLoopback || ifc.IsPointToPoint || IsLoopbackInterface(ifc.Name) {
			continue
		}
		if IsMeshInterface(ifc.Name, meshInterface) || IsVirtualOrTunnelInterface(ifc.Name) {
			continue
		}
		out = append(out, ifc.Name)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// UFWMDNSState is the serialised desired state for StateKeyUFWMDNS.
type UFWMDNSState struct {
	Interfaces    []string `json:"interfaces"`
	MeshInterface string   `json:"mesh_interface"`
}

// UFWRule represents one parsed rule line from `ufw show added`.
type UFWRule struct {
	Raw          string `json:"raw"`
	Interface    string `json:"interface"`
	Port         string `json:"port"`
	Proto        string `json:"proto"`
	IsAllow      bool   `json:"is_allow"`
	IsOutbound   bool   `json:"is_outbound"`
	IsKitManaged bool   `json:"is_kit_managed"`
}

type ufwSnapshot struct {
	Rules []string `json:"rules"`
}

// UFWProvider manages kit-owned mDNS rules in UFW and captures full rule-set
// snapshots for exact revert.
type UFWProvider struct {
	runner platform.CommandRunner
}

var _ contract.StateProvider = (*UFWProvider)(nil)

// NewUFWProvider returns a UFW StateProvider backed by runner.
func NewUFWProvider(runner platform.CommandRunner) *UFWProvider {
	return &UFWProvider{runner: runner}
}

// Name returns contract.ProviderUFW.
func (*UFWProvider) Name() contract.StateProviderName { return contract.ProviderUFW }

func (p *UFWProvider) run(ctx context.Context, args ...string) (platform.ExecResult, error) {
	runner := p.runner
	if ctxRunner := platform.CommandRunnerFromContext(ctx); ctxRunner != nil && runner == nil {
		runner = ctxRunner
	}
	if runner == nil {
		return platform.ExecResult{}, fmt.Errorf("%w: no command runner configured", ErrToolCommandFailed)
	}
	argv := append([]string{absUFWBin}, args...)
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv: argv,
		Env:  minimalToolEnv(),
	})
	if err != nil {
		return res, fmt.Errorf("run ufw %v: %w", args, err)
	}
	if res.ExitCode != 0 {
		return res, fmt.Errorf("%w: ufw %v exited %d: %s", ErrToolCommandFailed, args, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return res, nil
}

// ListRules reads all persisted UFW rules from `ufw show added`.
func (p *UFWProvider) ListRules(ctx context.Context) ([]UFWRule, error) {
	res, err := p.run(ctx, "show", "added")
	if err != nil {
		return nil, err
	}
	var rules []UFWRule
	for _, rawLine := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, ufwRulePrefix) {
			continue
		}
		rules = append(rules, ParseUFWRule(line))
	}
	return rules, nil
}

// ParseUFWRule extracts interface, port, protocol and comment markers from a
// `ufw show added` rule line.
func ParseUFWRule(line string) UFWRule {
	r := UFWRule{Raw: line}
	tokens := strings.Fields(line)
	if len(tokens) < 2 {
		return r
	}
	for i := 1; i < len(tokens); i++ {
		tok := tokens[i]
		switch tok {
		case "allow", "limit":
			r.IsAllow = true
		case "out":
			r.IsOutbound = true
		case "on":
			if i+1 < len(tokens) {
				r.Interface = tokens[i+1]
				i++
			}
		case "port":
			if i+1 < len(tokens) {
				r.Port = tokens[i+1]
				i++
			}
		case "proto":
			if i+1 < len(tokens) {
				r.Proto = tokens[i+1]
				i++
			}
		default:
			if port, proto, ok := strings.Cut(tok, "/"); ok && r.Port == "" {
				r.Port = port
				r.Proto = proto
			}
		}
	}
	if strings.Contains(line, ufwMDNSComment) {
		r.IsKitManaged = true
	}
	return r
}

// IsMDNSAllowRule reports whether r allows inbound or routed 5353/udp traffic.
func (r UFWRule) IsMDNSAllowRule() bool {
	if !r.IsAllow || r.IsOutbound {
		return false
	}
	return r.Port == mdnsPort && (r.Proto == mdnsProto || r.Proto == "")
}

// Read returns the current kit-managed mDNS interfaces in UFW as JSON.
func (p *UFWProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if key != StateKeyUFWMDNS {
		return contract.State{}, fmt.Errorf("%w: %q", ErrUnsupportedStateKey, key)
	}
	rules, err := p.ListRules(ctx)
	if err != nil {
		return contract.State{}, err
	}
	var ifaces []string
	for _, r := range rules {
		if r.IsMDNSAllowRule() && r.IsKitManaged && r.Interface != "" {
			ifaces = append(ifaces, r.Interface)
		}
	}
	slices.Sort(ifaces)
	raw, err := json.Marshal(UFWMDNSState{Interfaces: slices.Compact(ifaces)})
	if err != nil {
		return contract.State{}, fmt.Errorf("encode ufw state: %w", err)
	}
	return contract.State{Value: string(raw)}, nil
}

// Write reconciles kit-managed 5353/udp UFW rules to match want.
func (p *UFWProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if key != StateKeyUFWMDNS {
		return fmt.Errorf("%w: %q", ErrUnsupportedStateKey, key)
	}
	var target UFWMDNSState
	if err := json.Unmarshal([]byte(want.Value), &target); err != nil {
		return fmt.Errorf("decode ufw mdns state: %w", err)
	}
	for _, iface := range target.Interfaces {
		if IsMeshInterface(iface, target.MeshInterface) {
			return &ValidationError{
				Field:  string(ConfigKeyMDNSInterfaces),
				Value:  iface,
				Reason: errReasonMeshForbidden,
			}
		}
	}
	wantSet := make(map[string]bool, len(target.Interfaces))
	for _, iface := range target.Interfaces {
		wantSet[iface] = true
	}

	rules, err := p.ListRules(ctx)
	if err != nil {
		return err
	}
	haveSet := make(map[string]bool)
	for _, r := range rules {
		if !r.IsMDNSAllowRule() || !r.IsKitManaged {
			continue
		}
		if !wantSet[r.Interface] {
			args := ufwDeleteArgs(r.Raw)
			if _, err := p.run(ctx, args...); err != nil {
				return err
			}
			continue
		}
		haveSet[r.Interface] = true
	}

	sortedWant := slices.Clone(target.Interfaces)
	slices.Sort(sortedWant)
	for _, iface := range slices.Compact(sortedWant) {
		if haveSet[iface] {
			continue
		}
		if _, err := p.run(ctx,
			"allow", "in", "on", iface, "to", "any", "port", mdnsPort, "proto", mdnsProto,
			"comment", ufwMDNSComment,
		); err != nil {
			return err
		}
	}
	return nil
}

// Snapshot captures all current UFW rules for exact restore.
func (p *UFWProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	rules, err := p.ListRules(ctx)
	if err != nil {
		return contract.Snapshot{}, err
	}
	rawRules := make([]string, len(rules))
	for i, r := range rules {
		rawRules[i] = r.Raw
	}
	data, err := json.Marshal(ufwSnapshot{Rules: rawRules})
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("encode ufw snapshot: %w", err)
	}
	return contract.Snapshot{Provider: contract.ProviderUFW, Data: data}, nil
}

// Restore replays the exact rule list captured by Snapshot in its original
// order and precedence.
func (p *UFWProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if s.Provider != contract.ProviderUFW {
		return fmt.Errorf("%w: got %q, want %q", platform.ErrSnapshotProviderMismatch, s.Provider, contract.ProviderUFW)
	}
	var snap ufwSnapshot
	if err := json.Unmarshal(s.Data, &snap); err != nil {
		return fmt.Errorf("decode ufw snapshot: %w", err)
	}
	current, err := p.ListRules(ctx)
	if err != nil {
		return err
	}
	curRaw := make([]string, len(current))
	for i, r := range current {
		curRaw[i] = r.Raw
	}
	if slices.Equal(curRaw, snap.Rules) {
		return nil
	}
	// Delete current rules in reverse order and replay snap.Rules in exact order
	// so rule precedence matches the pre-apply snapshot byte for byte.
	for i := len(curRaw) - 1; i >= 0; i-- {
		if _, err := p.run(ctx, ufwDeleteArgs(curRaw[i])...); err != nil {
			return err
		}
	}
	for _, raw := range snap.Rules {
		args := ufwRuleArgs(raw)
		if len(args) == 0 {
			continue
		}
		if _, err := p.run(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}

func ufwRuleArgs(raw string) []string {
	trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "ufw"))
	if trimmed == "" {
		return nil
	}
	var args []string
	var cur strings.Builder
	var quote rune
	for _, ch := range trimmed {
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			} else {
				cur.WriteRune(ch)
			}
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == ' ' || ch == '\t':
			if cur.Len() > 0 {
				args = append(args, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(ch)
		}
	}
	if cur.Len() > 0 {
		args = append(args, cur.String())
	}
	return args
}

func ufwDeleteArgs(raw string) []string {
	return append([]string{"delete"}, ufwRuleArgs(raw)...)
}

// AvahiDaemonState records the live systemd unit-file and active state of
// avahi-daemon.
type AvahiDaemonState struct {
	Enabled       bool   `json:"enabled"`
	Active        bool   `json:"active"`
	UnitFileState string `json:"unit_file_state,omitempty"`
	ActiveState   string `json:"active_state,omitempty"`
}

// AvahiServiceProvider manages avahi-daemon via systemctl with full snapshot
// and restore support.
type AvahiServiceProvider struct {
	runner platform.CommandRunner
}

var _ contract.StateProvider = (*AvahiServiceProvider)(nil)

// NewAvahiServiceProvider returns a systemd StateProvider for avahi-daemon.
func NewAvahiServiceProvider(runner platform.CommandRunner) *AvahiServiceProvider {
	return &AvahiServiceProvider{runner: runner}
}

// Name returns contract.ProviderUnitMasks.
func (*AvahiServiceProvider) Name() contract.StateProviderName { return contract.ProviderUnitMasks }

func (p *AvahiServiceProvider) runAllowExit(ctx context.Context, args ...string) (platform.ExecResult, error) {
	runner := p.runner
	if ctxRunner := platform.CommandRunnerFromContext(ctx); ctxRunner != nil && runner == nil {
		runner = ctxRunner
	}
	if runner == nil {
		return platform.ExecResult{}, fmt.Errorf("%w: no command runner configured", ErrToolCommandFailed)
	}
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv: append([]string{absSystemctlBin}, args...),
		Env:  minimalToolEnv(),
	})
	if err != nil {
		return res, fmt.Errorf("run systemctl %v: %w", args, err)
	}
	return res, nil
}

func (p *AvahiServiceProvider) runChecked(ctx context.Context, args ...string) error {
	res, err := p.runAllowExit(ctx, args...)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: systemctl %v exited %d: %s", ErrToolCommandFailed, args, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// ReadState inspects the systemd unit-file and active state of avahi-daemon.
func (p *AvahiServiceProvider) ReadState(ctx context.Context) (AvahiDaemonState, error) {
	enRes, err := p.runAllowExit(ctx, "is-enabled", avahiServiceName)
	if err != nil {
		return AvahiDaemonState{}, err
	}
	actRes, err := p.runAllowExit(ctx, "is-active", avahiServiceName)
	if err != nil {
		return AvahiDaemonState{}, err
	}
	unitFileState := strings.TrimSpace(enRes.Stdout)
	activeState := strings.TrimSpace(actRes.Stdout)
	return AvahiDaemonState{
		Enabled:       enRes.ExitCode == 0 && (unitFileState == stateEnabled || unitFileState == stateEnabledRuntime),
		Active:        actRes.ExitCode == 0 && activeState == stateActive,
		UnitFileState: unitFileState,
		ActiveState:   activeState,
	}, nil
}

// Read returns AvahiDaemonState encoded as JSON.
func (p *AvahiServiceProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if key != StateKeyAvahiService {
		return contract.State{}, fmt.Errorf("%w: %q", ErrUnsupportedStateKey, key)
	}
	st, err := p.ReadState(ctx)
	if err != nil {
		return contract.State{}, err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return contract.State{}, fmt.Errorf("encode avahi service state: %w", err)
	}
	return contract.State{Value: string(raw)}, nil
}

// Write reconciles avahi-daemon to the desired enabled/active state.
func (p *AvahiServiceProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if key != StateKeyAvahiService {
		return fmt.Errorf("%w: %q", ErrUnsupportedStateKey, key)
	}
	var target AvahiDaemonState
	if err := json.Unmarshal([]byte(want.Value), &target); err != nil {
		return fmt.Errorf("decode avahi service state: %w", err)
	}
	return p.applyState(ctx, target)
}

func (p *AvahiServiceProvider) applyState(ctx context.Context, target AvahiDaemonState) error {
	cur, err := p.ReadState(ctx)
	if err != nil {
		return err
	}
	wantUnitFile := target.UnitFileState
	if wantUnitFile == "" {
		if target.Enabled {
			wantUnitFile = stateEnabled
		} else {
			wantUnitFile = stateDisabled
		}
	}

	// Unmask first when leaving a masked or masked-runtime state, or when we
	// need to start an inactive unit before re-applying a mask.
	unmasked := false
	switch cur.UnitFileState {
	case stateMasked:
		if wantUnitFile != stateMasked || (target.Active && !cur.Active) {
			if err := p.runChecked(ctx, "unmask", avahiServiceName); err != nil {
				return err
			}
			unmasked = true
		}
	case stateMaskedRuntime:
		if wantUnitFile != stateMaskedRuntime || (target.Active && !cur.Active) {
			if err := p.runChecked(ctx, "unmask", "--runtime", avahiServiceName); err != nil {
				return err
			}
			unmasked = true
		}
	}

	// For masked and masked-runtime targets, reconcile active state BEFORE
	// masking so a captured masked-but-active state is preserved. When the
	// unit is already active, skip restart so we never restart under a mask.
	if wantUnitFile == stateMasked || wantUnitFile == stateMaskedRuntime {
		if target.Active {
			if !cur.Active {
				if err := p.runChecked(ctx, "restart", avahiServiceName); err != nil {
					return err
				}
			}
		} else if cur.Active {
			if err := p.runChecked(ctx, "stop", avahiServiceName); err != nil {
				return err
			}
		}
		if cur.UnitFileState == wantUnitFile && !unmasked {
			return nil
		}
		if wantUnitFile == stateMaskedRuntime {
			return p.runChecked(ctx, "mask", "--runtime", avahiServiceName)
		}
		return p.runChecked(ctx, "mask", avahiServiceName)
	}

	switch wantUnitFile {
	case stateEnabled:
		if err := p.runChecked(ctx, "enable", avahiServiceName); err != nil {
			return err
		}
	case stateEnabledRuntime:
		// Clear persistent enablement first: `enable --runtime` only adds
		// /run links and does not remove existing /etc links.
		if cur.UnitFileState == stateEnabled {
			if err := p.runChecked(ctx, "disable", avahiServiceName); err != nil {
				return err
			}
		}
		if err := p.runChecked(ctx, "enable", "--runtime", avahiServiceName); err != nil {
			return err
		}
	case stateDisabled:
		if cur.UnitFileState == stateEnabledRuntime {
			if err := p.runChecked(ctx, "disable", "--runtime", avahiServiceName); err != nil {
				return err
			}
		}
		if err := p.runChecked(ctx, "disable", avahiServiceName); err != nil {
			return err
		}
	case stateStatic, stateIndirect:
		// Static/indirect units cannot be enabled directly; leave unit file untouched.
	}

	if target.Active {
		if err := p.runChecked(ctx, "restart", avahiServiceName); err != nil {
			return err
		}
	} else {
		if err := p.runChecked(ctx, "stop", avahiServiceName); err != nil {
			return err
		}
	}
	return nil
}

// Snapshot captures the current enabled/active state of avahi-daemon.
func (p *AvahiServiceProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	st, err := p.ReadState(ctx)
	if err != nil {
		return contract.Snapshot{}, err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("encode avahi service snapshot: %w", err)
	}
	return contract.Snapshot{Provider: contract.ProviderUnitMasks, Data: data}, nil
}

// Restore restores avahi-daemon to the exact enabled/active state in s.
func (p *AvahiServiceProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if s.Provider != contract.ProviderUnitMasks {
		return fmt.Errorf("%w: got %q, want %q", platform.ErrSnapshotProviderMismatch, s.Provider, contract.ProviderUnitMasks)
	}
	var st AvahiDaemonState
	if err := json.Unmarshal(s.Data, &st); err != nil {
		return fmt.Errorf("decode avahi service snapshot: %w", err)
	}
	return p.applyState(ctx, st)
}
