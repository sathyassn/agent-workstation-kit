package agentplacement

import (
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// The agent manager keeps its terminal shell setting internally and has no
// settings command, so setting it is a guided step for the person (EPC-010
// AC-11). The screenshots for each OS come from TSK-049.

const (
	handoverWhy    = "The agent manager starts its terminals with this shell, so terminals it opens run inside the agent-work ceiling."
	handoverWhyMac = "The agent manager starts its terminals with this shell, so terminals it opens run at the utility QoS and nice 5."
)

// AgentManagerSteps are the numbered steps for the person, with the exact
// value, how to verify and how to undo.
func (u *Unit) AgentManagerSteps() []string {
	verify := "Open a new terminal in the agent manager and run: cat /proc/self/cgroup. " +
		"The path contains agent-work.slice."
	if u.os == darwinOS {
		verify = "Open a new terminal in the agent manager and run: ps -o nice= -p $$. " +
			"It prints 5; the wrapper starts the shell at nice 5 and the utility QoS together."
	}
	return []string{
		"Open the agent manager's settings and find the terminal section.",
		"Set the terminal shell to " + u.wrapper() + " (no arguments).",
		"Close the settings. Terminals that are already open keep their old shell.",
		verify,
		"To undo, clear the terminal shell setting so the agent manager uses your login shell again.",
	}
}

// AgentManagerHandover is the structured hand-over for the setup run.
// Verification needs the person's evidence from inside the agent manager,
// so verify.argv is empty.
func (u *Unit) AgentManagerHandover(machine, account string) contract.Handover {
	undo := "Clear the agent manager's terminal shell setting."
	why := handoverWhy
	if u.os == darwinOS {
		why = handoverWhyMac
	}
	return contract.Handover{
		SchemaVersion: 1,
		Machine:       machine,
		Account:       account,
		Step:          "Set the agent manager's terminal shell to " + u.wrapper() + ".",
		Command: contract.HandoverCommand{
			Argv:    []string{},
			Display: "Agent manager > Settings > Terminal > Shell: " + u.wrapper(),
		},
		Why:    why,
		Verify: contract.HandoverVerify{Argv: []string{}},
		Undo:   &undo,
		Status: contract.HandoverOpen,
	}
}

// HandoverText renders the hand-over in the operating manual's HAND-OVER
// format, followed by the numbered steps.
func (u *Unit) HandoverText(machine, account string) string {
	h := u.AgentManagerHandover(machine, account)
	var b strings.Builder
	b.WriteString("HAND-OVER\n")
	b.WriteString("  Machine:  " + h.Machine + "\n")
	b.WriteString("  Account:  " + h.Account + "\n")
	b.WriteString("  Step:     " + h.Step + "\n")
	b.WriteString("  Command:  " + h.Command.Display + "\n")
	b.WriteString("  Verify:   " + u.AgentManagerSteps()[3] + "\n")
	b.WriteString("  Undo:     " + *h.Undo + "\n")
	b.WriteString("  Why:      " + h.Why + "\n")
	b.WriteString("Steps:\n")
	for i, s := range u.AgentManagerSteps() {
		b.WriteString("  " + string(rune('1'+i)) + ". " + s + "\n")
	}
	return b.String()
}
