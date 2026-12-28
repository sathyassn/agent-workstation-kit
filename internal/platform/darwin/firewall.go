package darwin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Keys of the provider AppFirewall.
const (
	AppFirewallKeyOn contract.StateKey = "app-firewall.on"
	// AppFirewallKeyStealth is whether the Mac stays silent when somebody asks for a
	// port that nothing uses. macOS uses it only while the firewall is on.
	AppFirewallKeyStealth contract.StateKey = "app-firewall.stealth"
)

// Values of both keys.
const (
	FirewallOn  = "on"
	FirewallOff = "off"
	// FirewallBlockAll is the value of AppFirewallKeyOn while the firewall blocks all
	// incoming connections (State 2). It is a value of its own, so an undo of on sees
	// that somebody chose it later. The kit never sets it.
	FirewallBlockAll = "block-all"
)

const (
	socketFilter = "/usr/libexec/ApplicationFirewall/socketfilterfw"
	askOn        = "--getglobalstate"
	askStealth   = "--getstealthmode"
	askBlockAll  = "--getblockall"
	askBuiltIn   = "--getallowsigned"
	// sshProgram is the program that macOS asks the firewall about for SSH.
	sshProgram = "/usr/libexec/sshd-keygen-wrapper"
	sshJob     = "system/com.openssh.sshd"
	launchctl  = "/bin/launchctl"
)

// The remote desktop that comes with macOS. Its launchd job names the program and the
// port.
const (
	ScreenSharingProgram = "/System/Library/CoreServices/RemoteManagement/screensharingd.bundle/Contents/MacOS/screensharingd"
	ScreenSharingPort    = 5900
)

// ProgramRule is what the firewall does with one program.
type ProgramRule string

// The rules of a program. ProgramUnknown is an answer that the kit does not understand.
const (
	ProgramPermitted ProgramRule = "permitted"
	ProgramBlocked   ProgramRule = "blocked"
	ProgramUnknown   ProgramRule = "unknown"
)

var (
	// ErrFirewallOutput reports text of the firewall that the kit does not
	// understand.
	ErrFirewallOutput = errors.New("the firewall of macOS gave text that the kit does not understand")
	// ErrFirewallNotChanged reports a change that macOS accepted and that the next
	// look does not show.
	ErrFirewallNotChanged = errors.New("the firewall of macOS did not change. If your organisation manages this Mac, only its administrator can change it")
)

// AppFirewall reads and changes the application firewall of macOS. That firewall
// decides for each program and knows no networks or ports.
type AppFirewall struct {
	// Host is the machine. Its zero value is this one.
	Host platform.HostReader
}

var _ contract.StateProvider = AppFirewall{}

// Name returns contract.ProviderAppFirewall.
func (AppFirewall) Name() contract.StateProviderName { return contract.ProviderAppFirewall }

// Keys are all keys.
func (AppFirewall) Keys() []contract.StateKey {
	return []contract.StateKey{AppFirewallKeyOn, AppFirewallKeyStealth}
}

// AppFirewallState is one look at the firewall.
type AppFirewallState struct {
	On, Stealth bool
	// BlockAll keeps out every program that macOS does not need, also SSH.
	BlockAll bool
	// BuiltIn lets programs that come with macOS in by themselves.
	BuiltIn bool
	// SSHPermitted is what the firewall says about the SSH server of macOS.
	SSHPermitted bool
}

// Look reads the firewall. It needs no administrator.
func (f AppFirewall) Look(ctx context.Context) (AppFirewallState, error) {
	var s AppFirewallState
	for _, q := range []struct {
		option string
		answer *bool
	}{
		{askOn, &s.On}, {askStealth, &s.Stealth}, {askBlockAll, &s.BlockAll}, {askBuiltIn, &s.BuiltIn},
	} {
		out, err := f.ask(ctx, q.option)
		on := false
		if err == nil {
			on, err = firewallSwitch(out)
		}
		if err != nil {
			return s, fmt.Errorf("%s: %w", q.option, err)
		}
		// The first answer can already say that everything is blocked.
		*q.answer = *q.answer || on
		s.BlockAll = s.BlockAll || firewallBlocksAll(out)
	}
	rule, err := f.Program(ctx, sshProgram)
	s.SSHPermitted = rule == ProgramPermitted
	return s, err
}

// Program returns what the firewall does with incoming connections to a program. A
// program without a rule is permitted, as long as the switches let it in.
func (f AppFirewall) Program(ctx context.Context, path string) (ProgramRule, error) {
	out, err := f.ask(ctx, "--getappblocked", path)
	switch {
	case err != nil:
		return ProgramUnknown, err
	case strings.Contains(out, "is permitted") || strings.Contains(out, "is not part of the firewall"):
		return ProgramPermitted, nil
	case strings.Contains(out, "is blocked"):
		return ProgramBlocked, nil
	}
	return ProgramUnknown, nil
}

// SSHServer reports whether macOS takes SSH connections (Remote Login). Only the
// status for a job that is not loaded means no. Every other failure is no answer.
func (f AppFirewall) SSHServer(ctx context.Context) (bool, error) {
	res, err := f.within(ctx).RunTool(ctx, launchctl, "print", sshJob)
	switch {
	case err != nil:
		return false, fmt.Errorf("ask launchd about SSH: %w", err)
	case res.ExitCode == launchctlNotFound:
		return false, nil
	case res.ExitCode != 0:
		return false, fmt.Errorf("launchd does not say whether SSH is on: %w", refused(res, "print", sshJob))
	}
	return true, nil
}

func (f AppFirewall) within(ctx context.Context) platform.HostReader {
	host := f.Host
	if inside := platform.CommandRunnerFromContext(ctx); inside != nil {
		host.Runner = inside
	}
	return host
}

func (f AppFirewall) ask(ctx context.Context, args ...string) (string, error) {
	out, err := f.within(ctx).Tool(ctx, append([]string{socketFilter}, args...)...)
	if err != nil {
		return "", fmt.Errorf("the firewall of macOS: %w", err)
	}
	return out, nil
}

// firewallSwitch reads the first line of an answer. Its last words differ from one
// macOS to the next: "on", "enabled", "ENABLED." or "enabled. (State = 1)".
func firewallSwitch(out string) (bool, error) {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	line, _, _ = strings.Cut(line, "(")
	if firewallBlocksAll(line) {
		return true, nil
	}
	words := strings.Fields(strings.ToLower(line))
	if len(words) > 0 {
		switch strings.Trim(words[len(words)-1], ".!") {
		case FirewallOn, "enabled":
			return true, nil
		case FirewallOff, "disabled":
			return false, nil
		}
	}
	return false, fmt.Errorf("%w: %q", ErrFirewallOutput, line)
}

// firewallBlocksAll reports the answer to --getglobalstate of a firewall that is on
// and blocks everything: "Firewall is blocking all non-essential incoming
// connections. (State = 2)".
func firewallBlocksAll(out string) bool {
	return strings.Contains(strings.ToLower(out), "is blocking all")
}

func appFirewallOptions(key contract.StateKey) (get, set string, err error) {
	switch key {
	case AppFirewallKeyOn:
		return askOn, "--setglobalstate", nil
	case AppFirewallKeyStealth:
		return askStealth, "--setstealthmode", nil
	}
	return "", "", fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
}

// Read returns on or off, and FirewallBlockAll for the firewall while it blocks all.
// Some versions of macOS say that only in the separate switch for Block All, so Read
// asks it too while the firewall is on. Without an answer there, Read fails.
func (f AppFirewall) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	get, _, err := appFirewallOptions(key)
	if err != nil {
		return contract.State{}, err
	}
	out, err := f.ask(ctx, get)
	if err != nil {
		return contract.State{}, err
	}
	if key == AppFirewallKeyOn && firewallBlocksAll(out) {
		return contract.State{Value: FirewallBlockAll}, nil
	}
	on, err := firewallSwitch(out)
	if err != nil {
		return contract.State{}, err
	}
	if !on {
		return contract.State{Value: FirewallOff}, nil
	}
	if key == AppFirewallKeyOn {
		all, err := f.blockAll(ctx)
		if err != nil {
			return contract.State{}, err
		}
		if all {
			return contract.State{Value: FirewallBlockAll}, nil
		}
	}
	return contract.State{Value: FirewallOn}, nil
}

// blockAll reads the separate switch for Block All.
func (f AppFirewall) blockAll(ctx context.Context) (bool, error) {
	out, err := f.ask(ctx, askBlockAll)
	if err == nil {
		var all bool
		if all, err = firewallSwitch(out); err == nil {
			return all, nil
		}
	}
	return false, fmt.Errorf("%s: %w", askBlockAll, err)
}

// Write changes key and looks again, because macOS can refuse a change without an
// error.
func (f AppFirewall) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	_, set, err := appFirewallOptions(key)
	if err != nil {
		return err
	}
	value := want.Value
	if want.Value == FirewallBlockAll && key == AppFirewallKeyOn {
		// The kit only turns on a firewall for which a person set Block All.
		all, err := f.blockAll(ctx)
		if err != nil {
			return fmt.Errorf("write %s: %w", key, err)
		}
		if !all {
			return fmt.Errorf("%w: wskit does not block all incoming connections. A person sets that: sudo %s --setblockall on",
				platform.ErrInvalidStateValue, socketFilter)
		}
		value = FirewallOn
	}
	if value != FirewallOn && value != FirewallOff {
		return fmt.Errorf("%w: %s cannot be %q", platform.ErrInvalidStateValue, key, want.Value)
	}
	if _, err := f.ask(ctx, set, value); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	now, err := f.Read(ctx, key)
	if err != nil {
		return err
	}
	if now != want {
		return fmt.Errorf("%w: %s is still %s", ErrFirewallNotChanged, key, now.Value)
	}
	return nil
}

// Snapshot holds both keys.
func (f AppFirewall) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	values := map[contract.StateKey]string{}
	for _, key := range f.Keys() {
		now, err := f.Read(ctx, key)
		if err != nil {
			return contract.Snapshot{}, fmt.Errorf("snapshot of the firewall: %w", err)
		}
		values[key] = now.Value
	}
	data, err := json.Marshal(values)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot of the firewall: %w", err)
	}
	return contract.Snapshot{Provider: f.Name(), Data: data}, nil
}

// Restore puts both keys back.
func (f AppFirewall) Restore(ctx context.Context, snap contract.Snapshot) error {
	if snap.Provider != f.Name() {
		return fmt.Errorf("%w: snapshot for %q", platform.ErrSnapshotProviderMismatch, snap.Provider)
	}
	var values map[contract.StateKey]string
	if err := json.Unmarshal(snap.Data, &values); err != nil {
		return fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	var failed []error
	for _, key := range f.Keys() {
		value, ok := values[key]
		if !ok {
			continue
		}
		// A key that has its value already is not written, such as Block All, which
		// the kit cannot set.
		if now, err := f.Read(ctx, key); err == nil && now.Value == value {
			continue
		}
		failed = append(failed, f.Write(ctx, key, contract.State{Value: value}))
	}
	return errors.Join(failed...)
}
