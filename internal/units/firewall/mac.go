package firewall

import (
	"context"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	macNoNetworks = "The firewall of macOS decides for each program and knows no networks. SSH stays reachable from every network that reaches this Mac"
	macMDNS       = "macOS goes on answering when others look for devices (Bonjour). The kit cannot turn that off, and mdns = \"on\" only leaves stealth mode as it is"
	macBlockAll   = "The firewall is set to block all incoming connections, and that also keeps SSH out. Set this off first: sudo " +
		"/usr/libexec/ApplicationFirewall/socketfilterfw --setblockall off"
	macBuiltIn = "The firewall does not let programs of macOS in by themselves, so it could keep SSH out. Set this on first: sudo " +
		"/usr/libexec/ApplicationFirewall/socketfilterfw --setallowsigned on"
	macSSHBlocked = "The firewall has a rule that keeps the SSH server out. Take it away first: sudo " +
		"/usr/libexec/ApplicationFirewall/socketfilterfw --unblockapp /usr/libexec/sshd-keygen-wrapper"
)

// onMac turns on the application firewall. It lets the SSH server of macOS in, so the
// kit needs no rule for the connection in use. The kit only makes sure of that before
// it turns the firewall on.
func (p *part) onMac(ctx context.Context, c config) (managed.Want, error) {
	now, err := p.mac.Look(ctx)
	if err != nil {
		return managed.Want{}, fmt.Errorf("firewall: %w", err)
	}
	server, err := p.mac.SSHServer(ctx)
	if err != nil {
		return managed.Want{}, fmt.Errorf("firewall: %w", err)
	}
	you, err := p.login(ctx)
	if err != nil {
		return managed.Want{}, err
	}
	// A firewall that blocks all incoming connections is on, and stays as it is.
	on := darwin.FirewallOn
	if live, err := p.mac.Read(ctx, darwin.AppFirewallKeyOn); err != nil {
		return managed.Want{}, fmt.Errorf("firewall: %w", err)
	} else if live.Value == darwin.FirewallBlockAll || now.BlockAll {
		// Also a firewall that is off while a person set Block All: on, it blocks all.
		on = darwin.FirewallBlockAll
	}
	w := managed.Want{Settings: []managed.Setting{
		{Provider: p.mac, Key: darwin.AppFirewallKeyOn, Value: on, Label: "The firewall of macOS"},
	}}
	// After the firewall is on, because macOS uses it only then.
	if c.mdns == mdnsOff {
		w.Settings = append(w.Settings, managed.Setting{
			Provider: p.mac, Key: darwin.AppFirewallKeyStealth, Value: darwin.FirewallOn,
			Label: "Stealth mode: no answer to somebody who looks for open ports",
		})
	}
	var notes []string
	w.Ways, notes = ways(c.remoteAccess, server)
	w.Notes = append(w.Notes, notes...)
	overNetwork := you.known && you.network()
	switch {
	case !you.known && !now.On:
		w.Blocked = append(w.Blocked, unknownLogin)
	case overNetwork && !c.remoteAccess:
		w.Blocked = append(w.Blocked, noAccessWanted(you))
	case overNetwork && you.Way == guard.RemoteDesktop && !now.On:
		if err := p.overDesktop(ctx, you, &w); err != nil {
			return managed.Want{}, err
		}
	case overNetwork && now.On:
		w.Notes = append(w.Notes, fmt.Sprintf("You are connected over %s, port %d. The firewall is on already, and the kit changes nothing about that program", you.through(), you.Local.Port()))
	case overNetwork:
		w.Notes = append(w.Notes, fmt.Sprintf("You are connected over %s, port %d. The firewall lets that program in", you.through(), you.Local.Port()))
	case you.known:
		w.Notes = append(w.Notes, you.atTheMachine())
	}
	switch {
	case !c.remoteAccess:
	case now.BlockAll: // macOS calls the firewall on then, and the kit does not set this off
		w.Blocked = append(w.Blocked, macBlockAll)
	case now.On:
	case !now.SSHPermitted:
		w.Blocked = append(w.Blocked, macSSHBlocked)
	case !now.BuiltIn:
		w.Blocked = append(w.Blocked, macBuiltIn)
	}
	w.Notes = append(w.Notes, macNoNetworks, macMDNS)
	return w, nil
}

// overDesktop asks what the firewall does with the remote desktop that the person uses
// now. Only a person at the Mac can confirm a change when nobody can tell.
func (p *part) overDesktop(ctx context.Context, you present, w *managed.Want) error {
	where := fmt.Sprintf("You are connected over the remote desktop, port %d. ", you.Local.Port())
	rule := darwin.ProgramUnknown
	if you.Local.Port() == darwin.ScreenSharingPort {
		var err error
		if rule, err = p.mac.Program(ctx, darwin.ScreenSharingProgram); err != nil {
			return fmt.Errorf("firewall: %w", err)
		}
	}
	switch rule {
	case darwin.ProgramPermitted:
		w.Notes = append(w.Notes, where+"The firewall lets Screen Sharing in")
	case darwin.ProgramBlocked:
		w.Blocked = append(w.Blocked, where+"The firewall has a rule that keeps Screen Sharing out. Take it away first: sudo "+
			"/usr/libexec/ApplicationFirewall/socketfilterfw --unblockapp "+darwin.ScreenSharingProgram)
	default:
		w.Ways = []guard.Way{guard.Console}
		w.Notes = append(w.Notes, where+"wskit cannot tell whether the firewall lets that program in, so this connection can end. Somebody has to confirm the change with a new login at the Mac itself")
	}
	return nil
}

func (p *part) checkMac(ctx context.Context, c config) ([]contract.CheckResult, error) {
	now, err := p.mac.Look(ctx)
	if err != nil {
		return nil, fmt.Errorf("firewall: %w", err)
	}
	if !c.remoteAccess {
		return nil, nil
	}
	wrong := ""
	switch {
	case now.BlockAll:
		wrong = "the firewall blocks all incoming connections, also SSH"
	case !now.SSHPermitted:
		wrong = "the firewall keeps the SSH server out"
	case !now.BuiltIn:
		wrong = "the firewall does not let programs of macOS in by themselves"
	}
	return []contract.CheckResult{result("SSH and the firewall", wrong, "the firewall lets the SSH server in")}, nil
}

func noAccessWanted(you present) string {
	return "You are connected over " + you.through() + ", and the plan of this machine takes no incoming access. " +
		"Run the command at the machine itself, or set remote_access = true"
}
