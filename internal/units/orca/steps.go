package orca

import (
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// The words in quotation marks are the ones Orca, macOS and wskit show. Their
// sources are in registry/sources.toml (orca-settings, orca-remote-servers).

// Setting is one choice of the request as `plan` shows it.
type Setting struct {
	Key     contract.ConfigKey `json:"key"`
	Value   string             `json:"value"`
	Default bool               `json:"default"`
	Reason  string             `json:"reason"`
}

// Step is something only a person can do, and how to see that it worked.
type Step struct {
	Do  string `json:"do"`
	See string `json:"see"`
}

const (
	valueOn   = "on"
	valueOff  = "off"
	valueNone = "none"

	reasonNoVersion = "Without a version the kit installs nothing; it checks the Orca that is there and prints the steps for a person."
	reasonVersion   = "The kit downloads this version from the maker's release page, compares the SHA-256 and checks the maker's signature. " +
		"An Orca that is already installed stays, also in another version."
	reasonStartSeparate = "On by default: in an account for agents Orca should be there after every sign-in."
	reasonStartSingle   = "Off by default: on your own Mac Orca connects to other computers, and you open it when you need it. " +
		"Set orca.start_at_login to true to change that."
	reasonStartExplicit = "Set explicitly in orca.start_at_login."

	remoteServers = `"Settings", "Remote Orca Servers"`
)

// Settings returns each choice with its value, whether it is the default,
// and the reason.
func (u *Unit) Settings() []Setting {
	version := Setting{Key: ConfigVersion, Value: valueNone, Default: true, Reason: reasonNoVersion}
	sum := Setting{Key: ConfigSHA256, Value: valueNone, Default: true, Reason: "Copy it from the .zip file's line on " + ReleasePage + "VERSION."}
	if u.version != "" {
		version.Value, version.Default, version.Reason = u.version, false, reasonVersion
		sum.Value, sum.Default, sum.Reason = u.sha256, false, "The download must match it: "+u.DownloadAddress()
	}
	start := Setting{Key: ConfigStartAtLogin, Value: valueOff, Default: !u.startExplicit, Reason: reasonStartSingle}
	if u.start {
		start.Value, start.Reason = valueOn, reasonStartSeparate
	}
	if u.startExplicit {
		start.Reason = reasonStartExplicit
	}
	return []Setting{version, sum, start}
}

// PlanText renders the settings as `plan` lines.
func (u *Unit) PlanText() string {
	var b strings.Builder
	for _, s := range u.Settings() {
		label := "default"
		if !s.Default {
			label = "explicit"
		}
		b.WriteString("Setting " + string(s.Key) + " = " + s.Value + " (" + label + "). " + s.Reason + "\n")
	}
	b.WriteString("Gap orca. Orca's terminal shell and the pairing live in Orca's own data, which the kit never opens. A person sets them.\n")
	return b.String()
}

// Steps lists what is left for a person. A step whose result the report
// already shows is left out.
func (u *Unit) Steps(r Report) []Step {
	var steps []Step
	if u.version == "" && r.App == "" {
		steps = append(steps, Step{
			Do: "Choose a version on " + ReleasePage + "VERSION. In the setup configuration, under [orca], set version to it and " +
				"sha256 to the value beside " + u.fileName("VERSION") + ". Then run: wskit orca apply --apply --config FILE",
			See: "The command prints \"Applied orca\".",
		})
	}
	if r.App != "" && r.State(CheckVersion) == StateFail {
		steps = append(steps, Step{
			Do: "Orca " + r.Version + " is installed and the profile names " + u.version + ". The kit does not replace it. " +
				"To keep it, set version and sha256 under [orca] to it. " +
				"To get a newer one, open Orca, \"Settings\", \"General\", \"Updates\", and click \"Check for Updates\".",
			See: u.seeCheck(CheckVersion),
		})
	}
	if u.start && r.State(CheckStart) == StateFail {
		steps = append(steps, Step{
			Do: "If another start entry names Orca, only one may stay. For one written by agent-placement, take Orca out of " +
				"agent_placement.launchers and run: " + u.placementCommand() + ". For one written by Orca's server command, run: " +
				"orca serve service uninstall. Then run: " + u.command(contract.VerbApply) + " --apply",
			See: u.seeCheck(CheckStart),
		})
	}
	if r.State(CheckPriority) == StateUnknown {
		steps = append(steps, Step{
			Do: "Open Orca from " + u.openFrom(r) + ". When macOS asks for access to a folder, click \"Allow\" for the folders " +
				"that hold projects; \"Don't Allow\" is safe for all others.",
			See: "The Orca window is open.",
		})
	}
	if r.State(CheckWrapper) != StatePass {
		steps = append(steps, Step{
			Do:  "Install the terminal shell with: " + u.placementCommand(),
			See: u.seeCheck(CheckWrapper),
		})
	}
	if r.State(CheckTerminal) != StatePass {
		steps = append(steps, Step{
			Do: "In Orca press Command and comma. Open \"Terminal\". Under \"Default shell\" choose \"Custom shell\" and enter: " +
				u.ShellWrapper() + ". Leave \"Shell arguments\" as it is (-l). Then open a new terminal; open ones keep their old shell.",
			See: "In the new terminal, ps -o nice=,pri= -p $$ prints 5 and 20, and " + u.seeCheck(CheckTerminal),
		})
	}
	if u.start {
		steps = append(steps,
			Step{
				Do: "Sign out of this account and sign in again at its desktop. If macOS shows that Orca can run in the background, leave it on " +
					"(\"System Settings\", \"General\", \"Login Items & Extensions\").",
				See: "Orca opens by itself, and " + u.seeCheck(CheckPriority),
			},
			Step{
				Do: "Pair a computer with this one. Here, in Orca: " + remoteServers + ". Under \"This computer\" click \"Share\" (or \"Manage\"), " +
					"choose \"Another device\", select the private network's address under \"Address\", and click \"Create link\". " +
					"The \"Access link\" works like a password: carry it only to that computer, and never into a chat, a file or an agent.",
				See: "The link is shown. After the other computer used it, it stands under \"Active links\".",
			})
	}
	return append(steps, Step{
		Do: "On the computer that connects, in Orca: " + remoteServers + ", \"Add server\". Paste the link into \"Access link\", " +
			"click \"Add server\", and click \"Connect\" if it is not connected.",
		See: "The server shows \"Connected\", and its projects open.",
	})
}

// command is a wskit orca command with the arguments of this request. The
// same command without them would be another request.
func (u *Unit) command(verb contract.Verb) string {
	return "wskit orca " + string(verb) + u.arguments
}

func (u *Unit) placementCommand() string {
	return "wskit agent-placement apply" + u.arguments + " --apply"
}

func (u *Unit) seeCheck(name contract.CheckName) string {
	return u.command(contract.VerbVerify) + " shows \"PASS " + string(name) + "\"."
}

func (u *Unit) openFrom(r Report) string {
	if r.App != "" {
		return r.App
	}
	return u.userApp()
}

// RevertSteps lists what a person does around a revert.
func (u *Unit) RevertSteps() []Step {
	return []Step{
		{
			Do: "In Orca open \"Settings\", \"Terminal\", \"Default shell\" and choose the system default, if you keep using Orca. " +
				"The shell setting stays in Orca's own data.",
			See: "A new terminal opens with your usual shell.",
		},
		{
			Do: "Close Orca's terminals and choose \"Quit Orca\" in its menu. If the kit still says that Orca runs, set start_at_login under [orca] " +
				"to false, run wskit orca apply --apply with that configuration, sign out and in, and revert again without opening Orca.",
			See: "wskit orca revert --apply does not say that Orca is running.",
		},
		{
			Do:  "If macOS asks whether the terminal app may change or delete other apps, allow it, or drag Orca to the Trash yourself and revert again.",
			See: u.userApp() + " is gone.",
		},
	}
}

// StepsText renders steps in the operating manual's HAND-OVER format.
func (u *Unit) StepsText(machine, account string, steps []Step) string {
	if len(steps) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("HAND-OVER\n  Machine:  " + machine + "\n  Account:  " + account + "\n")
	b.WriteString("  Step:     These steps need a person, in this order.\n")
	for i, s := range steps {
		b.WriteString("  " + strconv.Itoa(i+1) + ". " + s.Do + "\n     It worked when: " + s.See + "\n")
	}
	b.WriteString("  Verify:   " + u.command(contract.VerbVerify) + "\n")
	return b.String()
}
