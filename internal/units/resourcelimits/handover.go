package resourcelimits

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Screenshot paths following docs/standards/screenshots.md (TSK-049).
const (
	ScreenshotDockerDesktopMacOS = "docs/images/manual-steps/docker-desktop-memory.macos.png"
	ScreenshotOrbStackMacOS      = "docs/images/manual-steps/orbstack-memory.macos.png"

	defaultMacOSMachine     = "lab-mac"
	defaultMacOSAccount     = "lab-agent"
	defaultMacOSVMMemoryGiB = 8
	mibPerGiB               = 1024
	handoverSchemaVersion   = 1

	macOSVMCapGapNote  = "Docker Desktop and OrbStack run separate Linux VMs; their VM memory caps do not form one shared agent-work ceiling with the rest of agent work."
	macOSDropInOSScope = "macOS (Linux uses automated Slice=agent-work.slice drop-ins instead)"
)

// ManualStep describes one guided manual configuration step with OS scope,
// numbered instructions, exact value, verification, undo and screenshot pointer.
type ManualStep struct {
	ID             string
	Title          string
	OS             string
	ExactValue     string
	Steps          []string
	VerifyDisplay  string
	VerifyArgv     []string
	Undo           string
	ScreenshotPath string
	ScreenshotAlt  string
	Why            string
}

// MacOSContainerHandovers builds the Docker Desktop and OrbStack VM memory cap hand-overs.
func MacOSContainerHandovers(machine, account string, memoryGiB int) ([]contract.Handover, []ManualStep) {
	if strings.TrimSpace(machine) == "" {
		machine = defaultMacOSMachine
	}
	if strings.TrimSpace(account) == "" {
		account = defaultMacOSAccount
	}
	if memoryGiB <= 0 {
		memoryGiB = defaultMacOSVMMemoryGiB
	}
	memoryMiB := memoryGiB * mibPerGiB
	exactValue := fmt.Sprintf("%d GiB (%d MiB)", memoryGiB, memoryMiB)

	dockerUndo := "Open Docker Desktop -> Settings -> Resources -> Advanced, restore the earlier Memory limit value, and select Apply & Restart."
	orbUndo := "Open OrbStack -> Settings -> System -> Memory limit and restore the earlier value (or run `orb config set memory_mib <previous-mib>`)."

	steps := []ManualStep{
		{
			ID:         "docker-desktop-memory",
			Title:      "Docker Desktop VM memory cap (macOS)",
			OS:         macOSDropInOSScope,
			ExactValue: exactValue,
			Steps: []string{
				"Open Docker Desktop on macOS.",
				"Open Settings -> Resources -> Advanced.",
				fmt.Sprintf("Set Memory limit to %s.", exactValue),
				"Select Apply & Restart and wait for the Linux VM to finish restarting.",
			},
			VerifyDisplay:  "docker --context desktop-linux info --format '{{.OperatingSystem}}\\t{{.MemTotal}}'",
			VerifyArgv:     []string{runtimeDocker, argContext, dockerDesktopContext, argInfo, argFormat, argDockerInfoFormat},
			Undo:           dockerUndo,
			ScreenshotPath: ScreenshotDockerDesktopMacOS,
			ScreenshotAlt:  fmt.Sprintf("Docker Desktop Settings Resources Advanced panel with Memory limit set to %d GiB.", memoryGiB),
			Why:            macOSVMCapGapNote,
		},
		{
			ID:         "orbstack-memory",
			Title:      "OrbStack VM memory cap (macOS)",
			OS:         macOSDropInOSScope,
			ExactValue: exactValue,
			Steps: []string{
				"Open OrbStack on macOS.",
				fmt.Sprintf("Open Settings -> System -> Memory limit (or run `orb config set memory_mib %d`).", memoryMiB),
				fmt.Sprintf("Set the memory limit to %s and confirm the change.", exactValue),
			},
			VerifyDisplay:  "orb config get memory_mib",
			VerifyArgv:     []string{binOrb, argConfig, argGet, argMemoryMiB},
			Undo:           orbUndo,
			ScreenshotPath: ScreenshotOrbStackMacOS,
			ScreenshotAlt:  fmt.Sprintf("OrbStack Settings System panel with Memory limit set to %d GiB.", memoryGiB),
			Why:            macOSVMCapGapNote,
		},
	}

	handovers := make([]contract.Handover, 0, len(steps))
	for _, s := range steps {
		undoCopy := s.Undo
		handovers = append(handovers, contract.Handover{
			SchemaVersion: handoverSchemaVersion,
			Machine:       machine,
			Account:       account,
			Step:          fmt.Sprintf("%s: set to %s (screenshot: %s)", s.Title, s.ExactValue, s.ScreenshotPath),
			Command: contract.HandoverCommand{
				Argv:    []string{},
				Display: strings.Join(s.Steps, " "),
			},
			Why:    s.Why,
			Verify: contract.HandoverVerify{Argv: s.VerifyArgv},
			Undo:   &undoCopy,
			Probe:  &contract.Probe{Argv: s.VerifyArgv},
			Status: contract.HandoverOpen,
		})
	}
	return handovers, steps
}

// FormatMacOSContainerHandovers renders the deterministic golden text for macOS VM memory hand-overs.
func FormatMacOSContainerHandovers(machine, account string, memoryGiB int) string {
	_, steps := MacOSContainerHandovers(machine, account, memoryGiB)
	return FormatManualSteps(machine, account, steps)
}

// FormatManualSteps renders a list of ManualStep entries in the canonical
// numbered hand-over format shared by Apply events, CLI previews, and goldens.
func FormatManualSteps(machine, account string, steps []ManualStep) string {
	if strings.TrimSpace(machine) == "" {
		machine = defaultMacOSMachine
	}
	if strings.TrimSpace(account) == "" {
		account = defaultMacOSAccount
	}
	var b strings.Builder
	for i, s := range steps {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("HAND-OVER " + strconv.Itoa(i+1) + ": " + s.Title + "\n")
		b.WriteString("  Machine:    " + machine + "\n")
		b.WriteString("  Account:    " + account + "\n")
		b.WriteString("  OS:         " + s.OS + "\n")
		b.WriteString("  Exact cap:  " + s.ExactValue + "\n")
		b.WriteString("  Gap note:   " + s.Why + "\n")
		b.WriteString("  Screenshot: " + s.ScreenshotPath + " (TSK-049)\n")
		b.WriteString("  Steps:\n")
		for j, line := range s.Steps {
			b.WriteString("    " + strconv.Itoa(j+1) + ". " + line + "\n")
		}
		b.WriteString("  Verify:     " + s.VerifyDisplay + "\n")
		b.WriteString("  Undo:       " + s.Undo + "\n")
	}
	return b.String()
}
