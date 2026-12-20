package agentplacement

import (
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Setting is one placement layer as `plan` shows it.
type Setting struct {
	Key     contract.ConfigKey
	Value   string
	Default bool
	Reason  string
}

// Reasons shown in plan. Each states the value's cause and how to change it.
const (
	reasonHookSeparate = "On by default: this is a dedicated agent account, so every interactive shell it opens is agent work. " +
		"Set agent_placement.shell_hook to false to turn it off."
	reasonHookSingle = "Off by default: your own shells share this account, so your terminals stay outside the ceiling. " +
		"Set agent_placement.shell_hook to true to start every interactive shell inside it; " +
		"terminals the agent manager opens through agent-work-shell are placed either way."
	reasonHookExplicit   = "Set explicitly in agent_placement.shell_hook."
	reasonLaunchersOff   = "Off by default. To turn one on, list the app in agent_placement.launchers: "
	reasonLaunchersLinux = "a user unit (NAME.service) gets a drop-in with Slice=agent-work.slice; " +
		"a desktop file (NAME.desktop) gets a per-user override whose Exec lines start in the slice."
	reasonLaunchersMac = "the executable inside an app bundle (for example /Applications/NAME.app/Contents/MacOS/NAME) " +
		"gets a LaunchAgent that starts it at login at the utility QoS and nice 5."
	reasonLaunchersExplicit = "Set explicitly in agent_placement.launchers."
	reasonManagerShell      = "A guided step: set the agent manager's terminal shell to this path. It has no settings command."
	macGap                  = "macOS has no group memory ceiling: placement sets the utility QoS and nice 5 only."
	keyManagerShell         = contract.ConfigKey("agent_placement.agent_manager_shell")

	valueOn  = "on"
	valueOff = "off"
)

// Settings returns each layer with its value, whether it is the default, and
// the reason, for `plan`.
func (u *Unit) Settings() []Setting {
	hook := Setting{Key: ConfigShellHook, Value: valueOff, Default: !u.hookExplicit, Reason: reasonHookSingle}
	if u.hook {
		hook.Value = valueOn
	}
	switch {
	case u.hookExplicit:
		hook.Reason = reasonHookExplicit
	case u.topology == contract.TopologySeparate:
		hook.Reason = reasonHookSeparate
	}
	launchers := Setting{Key: ConfigLaunchers, Value: valueOff, Default: len(u.launchers) == 0, Reason: reasonLaunchersOff + reasonLaunchersLinux}
	if u.os == darwinOS {
		launchers.Reason = reasonLaunchersOff + reasonLaunchersMac
	}
	if len(u.launchers) > 0 {
		names := make([]string, 0, len(u.launchers))
		for _, l := range u.launchers {
			names = append(names, l.name)
		}
		launchers.Value, launchers.Reason = strings.Join(names, ", "), reasonLaunchersExplicit
	}
	manager := Setting{Key: keyManagerShell, Value: u.wrapper(), Default: true, Reason: reasonManagerShell}
	return []Setting{hook, launchers, manager}
}

// Gaps are the platform limits `plan` states for this unit.
func (u *Unit) Gaps() []string {
	gaps := []string{
		"A shell started with --norc, --noprofile or -f, a shell other than zsh or bash, and a zsh whose ZDOTDIR moves its startup files are not reached by the hook.",
	}
	if u.os == darwinOS {
		gaps = append([]string{macGap}, gaps...)
	}
	return gaps
}

// PlanText renders the settings and gaps as `plan` lines.
func (u *Unit) PlanText() string {
	var b strings.Builder
	for _, s := range u.Settings() {
		label := "default"
		if !s.Default {
			label = "explicit"
		}
		b.WriteString("Setting " + string(s.Key) + " = " + s.Value + " (" + label + "). " + s.Reason + "\n")
	}
	for _, g := range u.Gaps() {
		b.WriteString("Gap agent-placement. " + g + "\n")
	}
	return b.String()
}
