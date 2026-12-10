package firewall

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// StateKeyAppFirewallMDNS is the state key owned by the firewall unit on macOS.
const StateKeyAppFirewallMDNS contract.StateKey = "app-firewall.mdns"

const (
	absSocketFilterFWBin = "/usr/libexec/ApplicationFirewall/socketfilterfw"
	appRuleAllow         = "allow"
	appRuleBlock         = "block"
	fwOn                 = "on"
	fwOff                = "off"
	flagBlockApp         = "--blockapp"
	flagUnblockApp       = "--unblockapp"
)

// DefaultBonjourServices returns the macOS Bonjour-advertising services whose
// incoming Application Firewall rules are managed by the firewall mDNS setting.
func DefaultBonjourServices() []string {
	return []string{
		"/usr/sbin/mDNSResponder",
		"/usr/sbin/cupsd",
	}
}

// AppFirewallState captures the live macOS Application Firewall state read from
// socketfilterfw.
type AppFirewallState struct {
	GlobalEnabled bool              `json:"global_enabled"`
	StealthMode   bool              `json:"stealth_mode"`
	Apps          map[string]string `json:"apps"`
}

// AppFirewallMDNSState is the serialised desired mDNS state for macOS.
type AppFirewallMDNSState struct {
	StealthMode  bool     `json:"stealth_mode"`
	BlockBonjour bool     `json:"block_bonjour"`
	Services     []string `json:"services"`
}

// AppFirewallProvider manages macOS Application Firewall stealth mode and
// Bonjour-advertising service rules via socketfilterfw. It never touches pf.
type AppFirewallProvider struct {
	runner   platform.CommandRunner
	services []string
}

var _ contract.StateProvider = (*AppFirewallProvider)(nil)

// NewAppFirewallProvider returns a macOS Application Firewall StateProvider
// backed by runner. If services is empty, DefaultBonjourServices() is used.
func NewAppFirewallProvider(runner platform.CommandRunner, services []string) *AppFirewallProvider {
	svcs := services
	if len(svcs) == 0 {
		svcs = DefaultBonjourServices()
	}
	return &AppFirewallProvider{
		runner:   runner,
		services: append([]string(nil), svcs...),
	}
}

// Name returns contract.ProviderAppFirewall.
func (*AppFirewallProvider) Name() contract.StateProviderName { return contract.ProviderAppFirewall }

// Services returns a copy of the managed Bonjour-advertising service paths.
func (p *AppFirewallProvider) Services() []string {
	return append([]string(nil), p.services...)
}

func (p *AppFirewallProvider) run(ctx context.Context, args ...string) (platform.ExecResult, error) {
	runner := p.runner
	if ctxRunner := platform.CommandRunnerFromContext(ctx); ctxRunner != nil && runner == nil {
		runner = ctxRunner
	}
	if runner == nil {
		return platform.ExecResult{}, fmt.Errorf("%w: no command runner configured", ErrToolCommandFailed)
	}
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv: append([]string{absSocketFilterFWBin}, args...),
		Env:  minimalToolEnv(),
	})
	if err != nil {
		return res, fmt.Errorf("run socketfilterfw %v: %w", args, err)
	}
	if res.ExitCode != 0 {
		return res, fmt.Errorf("%w: socketfilterfw %v exited %d: %s",
			ErrToolCommandFailed, args, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return res, nil
}

// ReadState reads the live Application Firewall global state, stealth mode and
// per-application incoming connection rules.
func (p *AppFirewallProvider) ReadState(ctx context.Context) (AppFirewallState, error) {
	globalRes, err := p.run(ctx, "--getglobalstate")
	if err != nil {
		return AppFirewallState{}, err
	}
	stealthRes, err := p.run(ctx, "--getstealthmode")
	if err != nil {
		return AppFirewallState{}, err
	}
	appsRes, err := p.run(ctx, "--listapps")
	if err != nil {
		return AppFirewallState{}, err
	}
	return AppFirewallState{
		GlobalEnabled: parseSocketFilterEnabled(globalRes.Stdout),
		StealthMode:   parseSocketFilterEnabled(stealthRes.Stdout),
		Apps:          parseSocketFilterApps(appsRes.Stdout),
	}, nil
}

func parseSocketFilterEnabled(out string) bool {
	lower := strings.ToLower(out)
	return strings.Contains(lower, "enabled") && !strings.Contains(lower, "disabled")
}

func parseSocketFilterApps(out string) map[string]string {
	apps := make(map[string]string)
	var currentApp string
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if idx := strings.Index(line, ":"); idx != -1 && strings.Contains(line[idx+1:], "/") {
			rest := strings.TrimSpace(line[idx+1:])
			if strings.HasPrefix(rest, "/") {
				currentApp = rest
			}
			continue
		}
		if currentApp != "" {
			lower := strings.ToLower(line)
			switch {
			case strings.Contains(lower, "block"):
				apps[currentApp] = appRuleBlock
				currentApp = ""
			case strings.Contains(lower, "allow"):
				apps[currentApp] = appRuleAllow
				currentApp = ""
			}
		}
	}
	return apps
}

// Read returns the current Application Firewall state encoded as JSON.
func (p *AppFirewallProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if key != StateKeyAppFirewallMDNS {
		return contract.State{}, fmt.Errorf("%w: %q", ErrUnsupportedStateKey, key)
	}
	st, err := p.ReadState(ctx)
	if err != nil {
		return contract.State{}, err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return contract.State{}, fmt.Errorf("encode app-firewall state: %w", err)
	}
	return contract.State{Value: string(raw)}, nil
}

// Write applies stealth mode and Bonjour-advertising service rules via
// socketfilterfw.
func (p *AppFirewallProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if key != StateKeyAppFirewallMDNS {
		return fmt.Errorf("%w: %q", ErrUnsupportedStateKey, key)
	}
	var target AppFirewallMDNSState
	if err := json.Unmarshal([]byte(want.Value), &target); err != nil {
		return fmt.Errorf("decode app-firewall mdns state: %w", err)
	}
	if _, err := p.run(ctx, "--setglobalstate", fwOn); err != nil {
		return err
	}
	stealthArg := fwOff
	if target.StealthMode {
		stealthArg = fwOn
	}
	if _, err := p.run(ctx, "--setstealthmode", stealthArg); err != nil {
		return err
	}
	svcs := target.Services
	if len(svcs) == 0 {
		svcs = p.services
	}
	for _, svc := range svcs {
		if _, err := p.run(ctx, "--add", svc); err != nil {
			return err
		}
		action := flagUnblockApp
		if target.BlockBonjour {
			action = flagBlockApp
		}
		if _, err := p.run(ctx, action, svc); err != nil {
			return err
		}
	}
	return nil
}

// Snapshot captures the full Application Firewall state for exact restore.
func (p *AppFirewallProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	st, err := p.ReadState(ctx)
	if err != nil {
		return contract.Snapshot{}, err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("encode app-firewall snapshot: %w", err)
	}
	return contract.Snapshot{Provider: contract.ProviderAppFirewall, Data: data}, nil
}

// Restore returns the Application Firewall to the exact state captured by s.
func (p *AppFirewallProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if s.Provider != contract.ProviderAppFirewall {
		return fmt.Errorf("%w: got %q, want %q", platform.ErrSnapshotProviderMismatch, s.Provider, contract.ProviderAppFirewall)
	}
	var snap AppFirewallState
	if err := json.Unmarshal(s.Data, &snap); err != nil {
		return fmt.Errorf("decode app-firewall snapshot: %w", err)
	}
	current, err := p.ReadState(ctx)
	if err != nil {
		return err
	}

	curApps := slices.Sorted(maps.Keys(current.Apps))
	for _, app := range curApps {
		if _, existed := snap.Apps[app]; !existed {
			if _, err := p.run(ctx, "--remove", app); err != nil {
				return err
			}
		}
	}
	snapApps := slices.Sorted(maps.Keys(snap.Apps))
	for _, app := range snapApps {
		rule := snap.Apps[app]
		if _, err := p.run(ctx, "--add", app); err != nil {
			return err
		}
		action := flagUnblockApp
		if rule == appRuleBlock {
			action = flagBlockApp
		}
		if _, err := p.run(ctx, action, app); err != nil {
			return err
		}
	}

	stealthArg := fwOff
	if snap.StealthMode {
		stealthArg = fwOn
	}
	if _, err := p.run(ctx, "--setstealthmode", stealthArg); err != nil {
		return err
	}

	globalArg := fwOff
	if snap.GlobalEnabled {
		globalArg = fwOn
	}
	if _, err := p.run(ctx, "--setglobalstate", globalArg); err != nil {
		return err
	}
	return nil
}
