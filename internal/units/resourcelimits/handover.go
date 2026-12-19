package resourcelimits

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	// LinuxWrapperPath is the staged agent-work terminal shell wrapper on Linux.
	LinuxWrapperPath = "/opt/agent-workstation-kit/scripts/agent-work-shell"
	// MacOSWrapperPath is the unit-owned agent-work terminal shell wrapper on
	// macOS, installed outside the staged /opt/agent-workstation-kit tree.
	MacOSWrapperPath = darwin.DefaultAgentWorkWrapperPath

	osNameLinux  = "linux"
	osNameDarwin = "darwin"
	osNameMacOS  = "macos"

	defaultMachineLabel = "the target workstation"
	defaultAccountLabel = "agent-01"

	agentManagerSettingPath = "Settings -> Terminal -> Terminal shell (terminalDefaultShell)"
	agentManagerDocsPath    = "docs/07-security-and-resources.md#agent-manager-terminals"
	verifyProgramName       = "wskit"
	verifyTerminalSubcmd    = "verify-terminal"
	verifyOSFlag            = "--os"
	verifyQoSFlag           = "--qos"
	verifyMinNiceFlag       = "--min-nice"
	capTaskpolicy           = "taskpolicy"
	capAgentTerminalShell   = "Agent terminal shell"
	defaultMeasuredP95Label = "measured p95"
	qosLabelNone            = "none"
)

// IntPtr returns a pointer to v for optional integer override fields such as
// HandoverOptions.Nice and VerifyTerminalOptions.MinNice where 0 is a valid
// explicit override.
func IntPtr(v int) *int { return &v }

// HandoverOptions configures the agent-manager terminal-shell hand-over for
// either Linux or macOS.
type HandoverOptions struct {
	OS      string
	Machine string
	Account string
	QoS     darwin.QoSClass
	// Nice is the configured macOS nice increment; nil uses the default (5),
	// whereas a pointer to 0 explicitly opts out of renicing.
	Nice *int
}

// AgentManagerShellHandover builds the structured contract.Handover for
// setting the agent manager's terminal shell on Linux or macOS (TSK-032 AC-3,
// AC-5; EPC-010 AC-11).
func AgentManagerShellHandover(opts HandoverOptions) (contract.Handover, error) {
	normOS, err := normaliseOS(opts.OS)
	if err != nil {
		return contract.Handover{}, err
	}
	machine := strings.TrimSpace(opts.Machine)
	if machine == "" {
		machine = defaultMachineLabel
	}
	account := strings.TrimSpace(opts.Account)
	if account == "" {
		account = defaultAccountLabel
	}
	qos := opts.QoS
	if qos == "" {
		qos = defaultDarwinWantQoS
	}
	if !qos.Valid() {
		return contract.Handover{}, fmt.Errorf("%w: invalid macOS QoS", ErrInvalidInput)
	}
	nice := defaultDarwinMinNice
	if opts.Nice != nil {
		nice = *opts.Nice
	}
	if nice < 0 || nice > 20 {
		return contract.Handover{}, fmt.Errorf("%w: nice must be in 0..20", ErrInvalidInput)
	}

	if normOS == osNameLinux {
		undo := "Open Orca -> " + agentManagerSettingPath + ", clear the custom shell value so Orca falls back to the account's default login shell, save, and open a new terminal."
		verifyArgv := []string{verifyProgramName, contract.UnitResourceLimits.String(), verifyTerminalSubcmd, verifyOSFlag, osNameLinux}
		return contract.Handover{
			SchemaVersion: 1,
			Machine:       machine,
			Account:       account,
			Step:          "Set the agent manager's terminal shell to " + LinuxWrapperPath + " in Orca (" + agentManagerSettingPath + ")",
			Command: contract.HandoverCommand{
				Argv: []string{LinuxWrapperPath},
				Display: "1. Open Orca as " + account + ". " +
					"2. Open " + agentManagerSettingPath + ". " +
					"3. Enter the exact value " + LinuxWrapperPath + " and save. " +
					"4. Open a new terminal in Orca and run: " + strings.Join(verifyArgv, " "),
			},
			Why: "Orca stores terminalDefaultShell in its local profile database with no settings CLI, so setup cannot script it. " +
				"Running new terminals through agent-work-shell places each agent terminal inside agent-work.slice under the memory and CPU ceiling.",
			Verify: contract.HandoverVerify{Argv: verifyArgv},
			Undo:   &undo,
			Probe:  &contract.Probe{Argv: verifyArgv},
			Status: contract.HandoverOpen,
		}, nil
	}

	undo := "Open Orca -> " + agentManagerSettingPath + ", clear the custom shell value so Orca falls back to /bin/zsh, save, and open a new terminal."
	verifyArgv := []string{verifyProgramName, contract.UnitResourceLimits.String(), verifyTerminalSubcmd, verifyOSFlag, osNameDarwin}
	if qos != defaultDarwinWantQoS || nice != defaultDarwinMinNice {
		verifyArgv = append(verifyArgv, verifyQoSFlag, qos.String(), verifyMinNiceFlag, strconv.Itoa(nice))
	}
	policySummary := fmt.Sprintf("%s QoS with nice %d", qos, nice)
	toolSummary := "taskpolicy and nice"
	switch {
	case !qos.IsTaskpolicyClamp() && nice == 0:
		policySummary = "default QoS (clamping disabled) with nice 0 (renicing disabled)"
		toolSummary = "the login shell"
	case !qos.IsTaskpolicyClamp():
		policySummary = fmt.Sprintf("default QoS (clamping disabled) with nice %d", nice)
		toolSummary = "nice"
	case nice == 0:
		policySummary = fmt.Sprintf("%s QoS with nice 0 (renicing disabled)", qos)
		toolSummary = capTaskpolicy
	}
	return contract.Handover{
		SchemaVersion: 1,
		Machine:       machine,
		Account:       account,
		Step:          "Set the agent manager's terminal shell to " + MacOSWrapperPath + " in Orca (" + agentManagerSettingPath + ")",
		Command: contract.HandoverCommand{
			Argv: []string{MacOSWrapperPath},
			Display: "1. Open Orca in the " + account + " graphical session. " +
				"2. Open " + agentManagerSettingPath + ". " +
				"3. Enter the exact value " + MacOSWrapperPath + " (runs the shell at " + policySummary + ") and save. " +
				"4. Open a new terminal in Orca and run: " + strings.Join(verifyArgv, " "),
		},
		Why: "Orca stores terminalDefaultShell in its local profile database with no settings CLI, so setup cannot script it. " +
			"Running new terminals through the macOS agent-work wrapper starts every agent shell at " + policySummary + " via " + toolSummary + ".",
		Verify: contract.HandoverVerify{Argv: verifyArgv},
		Undo:   &undo,
		Probe:  &contract.Probe{Argv: verifyArgv},
		Status: contract.HandoverOpen,
	}, nil
}

// FormatHandoverPlain renders h as the canonical plain-text HAND-OVER block
// with numbered steps, exact value, verification command, undo step, and docs link.
func FormatHandoverPlain(h contract.Handover) string {
	var b bytes.Buffer
	b.WriteString("HAND-OVER\n")
	b.Write(fmt.Appendf(nil, "  Machine:  %s\n", h.Machine))
	b.Write(fmt.Appendf(nil, "  Account:  %s\n", h.Account))
	b.Write(fmt.Appendf(nil, "  Step:     %s\n", h.Step))
	if len(h.Command.Argv) > 0 {
		b.Write(fmt.Appendf(nil, "  Value:    %s\n", h.Command.Argv[0]))
	}
	b.Write(fmt.Appendf(nil, "  Steps:    %s\n", h.Command.Display))
	b.Write(fmt.Appendf(nil, "  Why:      %s\n", h.Why))
	if len(h.Verify.Argv) > 0 {
		b.Write(fmt.Appendf(nil, "  Verify:   %s\n", strings.Join(h.Verify.Argv, " ")))
	}
	if h.Undo != nil && strings.TrimSpace(*h.Undo) != "" {
		b.Write(fmt.Appendf(nil, "  Undo:     %s\n", *h.Undo))
	}
	b.Write(fmt.Appendf(nil, "  Guide:    %s\n", agentManagerDocsPath))
	return b.String()
}

func normaliseOS(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case osNameLinux:
		return osNameLinux, nil
	case osNameDarwin, osNameMacOS:
		return osNameDarwin, nil
	default:
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "ubuntu") {
			return osNameLinux, nil
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "macos") {
			return osNameDarwin, nil
		}
		return "", fmt.Errorf("%w: unsupported OS %q (want linux or darwin)", ErrInvalidInput, raw)
	}
}
