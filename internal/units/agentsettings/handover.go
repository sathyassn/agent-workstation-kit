package agentsettings

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	handoverSchemaVersion = 1

	cmdWskit  = "wskit"
	cmdDoctor = "doctor"

	screenshotStatusPendingTSK049 = "pending-TSK-049"

	screenshotClaudeRouteLinux = "docs/images/manual-steps/claude-instructions-route-linux.png"
	screenshotClaudeRouteMacOS = "docs/images/manual-steps/claude-instructions-route-macos.png"
	screenshotCodexTrustLinux  = "docs/images/manual-steps/codex-folder-trust-linux.png"
	screenshotCodexTrustMacOS  = "docs/images/manual-steps/codex-folder-trust-macos.png"

	defaultMachinePlaceholder = "the target workstation"
	defaultAccountPlaceholder = "the agent account"
)

// ScreenshotRef identifies one sanitised screenshot slot tracked by TSK-049.
type ScreenshotRef struct {
	Path    string `json:"path"`
	OS      string `json:"os"`
	AltText string `json:"alt_text"`
	Status  string `json:"status"`
}

// GuidedStep packages a numbered manual procedure, its exact value, verify and
// undo steps, TSK-049 screenshot references, and the structured contract.Handover.
type GuidedStep struct {
	ID            string            `json:"id"`
	Title         string            `json:"title"`
	OS            string            `json:"os"`
	Machine       string            `json:"machine"`
	Account       string            `json:"account"`
	Why           string            `json:"why"`
	ExactValue    string            `json:"exact_value"`
	NumberedSteps []string          `json:"numbered_steps"`
	VerifySteps   []string          `json:"verify_steps"`
	UndoSteps     []string          `json:"undo_steps"`
	Screenshots   []ScreenshotRef   `json:"screenshots"`
	Handover      contract.Handover `json:"handover"`
}

func defaultMachineAccount(machine, account string) (m, a string) {
	m = strings.TrimSpace(machine)
	if m == "" {
		m = defaultMachinePlaceholder
	}
	a = strings.TrimSpace(account)
	if a == "" {
		a = defaultAccountPlaceholder
	}
	return m, a
}

// ClaudeRouteGuidedStep builds the guided manual step and setup hand-over for
// configuring the Claude Code user-scope instructions route on Linux or macOS.
func ClaudeRouteGuidedStep(osName, machine, account string) GuidedStep {
	normOS := NormaliseOS(osName)
	m, a := defaultMachineAccount(machine, account)

	var profileHomesPath, screenshotPath, screenshotAlt string
	if normOS == OSMacOS {
		profileHomesPath = "settings.json inside each profile home under ~/Library/Application Support/orca/claude-profiles/<profile>"
		screenshotPath = screenshotClaudeRouteMacOS
		screenshotAlt = "Claude Code user-scope settings.json on macOS showing pluginConfigs.cc-plugin-agents-md@builtin.options.instructionFiles set to claude-md-and-agents-md and a worktree session loading workspace AGENTS.md without an external-imports prompt"
	} else {
		normOS = OSLinux
		profileHomesPath = "settings.json inside each profile home under ~/.config/orca/claude-profiles/<profile>"
		screenshotPath = screenshotClaudeRouteLinux
		screenshotAlt = "Claude Code user-scope settings.json on Linux showing pluginConfigs.cc-plugin-agents-md@builtin.options.instructionFiles set to claude-md-and-agents-md and a worktree session loading workspace AGENTS.md without an external-imports prompt"
	}

	exactVal := fmt.Sprintf(`%s = %q`, ClaudeInstructionFilesPath, RouteClaudeMDAndAgentsMD)
	undo := "Run `wskit agent-settings revert` to restore every backed-up settings.json file, or remove the instructionFiles entry from each user-scope settings.json file."

	numbered := []string{
		"Open ~/.claude/settings.json in the target account (never a project-level .claude/settings.json, which ignores this option).",
		fmt.Sprintf("Merge %q: %q under pluginConfigs -> %q -> options, leaving every other setting unchanged.", ClaudeKeyInstructionFiles, RouteClaudeMDAndAgentsMD, ClaudeKeyAgentsMDPlugin),
		fmt.Sprintf("Repeat the same merge for every agent-manager Claude profile home at %s.", profileHomesPath),
		"Check every configured code root and workspace root for a parent CLAUDE.md that imports @AGENTS.md and remove that standalone import line (or run `wskit agent-settings apply` for managed files).",
	}
	verify := []string{
		"Run `wskit doctor` and confirm no Claude config home is missing the instructions route and no parent CLAUDE.md imports @AGENTS.md.",
		"Start a new Claude Code session inside a child repository or Git worktree under the workspace root.",
		"Confirm the workspace AGENTS.md instructions are in context and no external-imports approval prompt appears.",
	}
	undoSteps := []string{
		"Run `wskit agent-settings revert` to restore every user-scope settings.json and managed CLAUDE.md from its backup.",
		"If edited manually, remove the `instructionFiles` key from each user-scope settings.json file and restore any removed @AGENTS.md line.",
	}

	handover := contract.Handover{
		SchemaVersion: handoverSchemaVersion,
		Machine:       m,
		Account:       a,
		Step:          "Set Claude Code user-scope instructions route in every Claude config home",
		Command: contract.HandoverCommand{
			Argv:    []string{cmdWskit, string(contract.UnitAgentSettings), string(contract.VerbApply)},
			Display: fmt.Sprintf("Set %s in ~/.claude/settings.json and %s", exactVal, profileHomesPath),
		},
		Why: ReasonClaudeInstructionsRoute,
		Verify: contract.HandoverVerify{
			Argv: []string{cmdWskit, cmdDoctor},
		},
		Undo:   &undo,
		Probe:  &contract.Probe{Argv: []string{cmdWskit, cmdDoctor}},
		Status: contract.HandoverOpen,
	}

	return GuidedStep{
		ID:            "claude-instructions-route-" + normOS,
		Title:         "Claude Code instructions route (" + normOS + ")",
		OS:            normOS,
		Machine:       m,
		Account:       a,
		Why:           ReasonClaudeInstructionsRoute,
		ExactValue:    exactVal,
		NumberedSteps: numbered,
		VerifySteps:   verify,
		UndoSteps:     undoSteps,
		Screenshots: []ScreenshotRef{
			{
				Path:    screenshotPath,
				OS:      normOS,
				AltText: screenshotAlt,
				Status:  screenshotStatusPendingTSK049,
			},
		},
		Handover: handover,
	}
}

// CodexFolderTrustGuidedStep builds the guided manual step and setup hand-over
// for answering Codex CLI's folder-trust prompt and maintaining per-home trust
// entries on Linux or macOS.
func CodexFolderTrustGuidedStep(osName, machine, account string) GuidedStep {
	normOS := NormaliseOS(osName)
	m, a := defaultMachineAccount(machine, account)

	var codexHomesDesc, screenshotPath, screenshotAlt string
	if normOS == OSMacOS {
		codexHomesDesc = "~/.codex/config.toml and each account home under ~/Library/Application Support/orca/codex-accounts/<account>/config.toml (leave Orca's own Codex runtime home unchanged)"
		screenshotPath = screenshotCodexTrustMacOS
		screenshotAlt = "Codex CLI folder-trust prompt on macOS showing an owned workspace repository trusted with trust_level = trusted"
	} else {
		normOS = OSLinux
		codexHomesDesc = "~/.codex/config.toml and each account home under ~/.config/orca/codex-accounts/<account>/config.toml (leave Orca's own Codex runtime home unchanged)"
		screenshotPath = screenshotCodexTrustLinux
		screenshotAlt = "Codex CLI folder-trust prompt on Linux showing an owned workspace repository trusted with trust_level = trusted"
	}

	exactVal := fmt.Sprintf(`[projects."<owned-repo-path>"] %s = %q`, CodexTrustLevelKey, CodexTrustLevelValue)
	undo := "Remove the `[projects.\"<repo-path>\"]` trust_level entry from each Codex config.toml file so Codex prompts again on the next launch."

	numbered := []string{
		"Confirm the repository belongs to your owner allowlist; never trust third-party or untrusted clones.",
		"Start Codex CLI inside the owned repository and accept the folder-trust prompt (option 1: trust this directory) when prompted.",
		fmt.Sprintf("Verify or add `[projects.\"<repo-path>\"]` with `%s = %q` in %s.", CodexTrustLevelKey, CodexTrustLevelValue, codexHomesDesc),
		"Repeat after cloning a new owned repository (upkeep runs at triggers such as setup or clone, never on a timer).",
	}
	verify := []string{
		"Start a new Codex CLI session inside the owned child repository or worktree and confirm the workspace AGENTS.md is loaded with no folder-trust prompt.",
		"Start Codex CLI in a separate third-party clone (or inspect config.toml) and confirm third-party repositories are not trusted automatically.",
	}
	undoSteps := []string{
		"Open ~/.codex/config.toml and each per-account Codex config.toml file.",
		"Delete the `[projects.\"<repo-path>\"]` section (or its `trust_level = \"trusted\"` line) for the repository you want to untrust.",
	}

	handover := contract.Handover{
		SchemaVersion: handoverSchemaVersion,
		Machine:       m,
		Account:       a,
		Step:          "Trust owned workspace repositories in Codex CLI",
		Command: contract.HandoverCommand{
			Argv:    []string{"codex"},
			Display: fmt.Sprintf("Accept the Codex folder-trust prompt for owned repositories (%s) in %s", exactVal, codexHomesDesc),
		},
		Why: "Allows Codex CLI to load workspace instructions and run without repeated folder-trust prompts in owned repositories while keeping third-party clones untrusted.",
		Verify: contract.HandoverVerify{
			Argv: []string{cmdWskit, cmdDoctor},
		},
		Undo:   &undo,
		Probe:  &contract.Probe{Argv: []string{cmdWskit, cmdDoctor}},
		Status: contract.HandoverOpen,
	}

	return GuidedStep{
		ID:            "codex-folder-trust-" + normOS,
		Title:         "Codex CLI folder-trust prompt (" + normOS + ")",
		OS:            normOS,
		Machine:       m,
		Account:       a,
		Why:           handover.Why,
		ExactValue:    exactVal,
		NumberedSteps: numbered,
		VerifySteps:   verify,
		UndoSteps:     undoSteps,
		Screenshots: []ScreenshotRef{
			{
				Path:    screenshotPath,
				OS:      normOS,
				AltText: screenshotAlt,
				Status:  screenshotStatusPendingTSK049,
			},
		},
		Handover: handover,
	}
}

// PersonOwnedClaudeMDGuidedStep builds the guided manual step and setup
// hand-over for a person-owned parent CLAUDE.md that still imports @AGENTS.md.
// The unit never edits a person-owned CLAUDE.md directly.
func PersonOwnedClaudeMDGuidedStep(osName, machine, account, filePath string, matches []ClaudeMDImportMatch) GuidedStep {
	normOS := NormaliseOS(osName)
	if normOS != OSMacOS {
		normOS = OSLinux
	}
	m, a := defaultMachineAccount(machine, account)
	cleanPath := filepath.Clean(filePath)

	lineDescParts := make([]string, 0, len(matches))
	exactLines := make([]string, 0, len(matches))
	for _, match := range matches {
		lineDescParts = append(lineDescParts, fmt.Sprintf("line %d (%q)", match.LineNumber, match.Line))
		exactLines = append(exactLines, match.Line)
	}
	linesSummary := strings.Join(lineDescParts, ", ")
	if linesSummary == "" {
		linesSummary = fmt.Sprintf("the standalone %q import line", importBareAgentsMD)
	}
	exactVal := importBareAgentsMD
	if len(exactLines) > 0 {
		exactVal = strings.Join(exactLines, "\n")
	}

	var screenshotPath string
	if normOS == OSMacOS {
		screenshotPath = screenshotClaudeRouteMacOS
	} else {
		screenshotPath = screenshotClaudeRouteLinux
	}

	undo := fmt.Sprintf("Restore %s from your backup or re-insert %s at the original line.", cleanPath, linesSummary)
	numbered := []string{
		fmt.Sprintf("Back up %s before editing (this file is marked person-owned, so wskit never edits it).", cleanPath),
		fmt.Sprintf("Open %s and remove %s, leaving every other line unchanged.", cleanPath, linesSummary),
		"Save the file and confirm your user-scope Claude settings already set " + ClaudeInstructionFilesPath + ` = "` + RouteClaudeMDAndAgentsMD + `".`,
	}
	verify := []string{
		"Run `wskit doctor` and confirm " + cleanPath + " is no longer reported.",
		"Start a new Claude Code session in a child repository or worktree under " + filepath.Dir(cleanPath) + " and confirm the workspace AGENTS.md is in context with no external-imports prompt.",
	}
	undoSteps := []string{
		fmt.Sprintf("Re-add the removed line (%s) to %s, or restore the file from your backup.", exactVal, cleanPath),
	}

	handover := contract.Handover{
		SchemaVersion: handoverSchemaVersion,
		Machine:       m,
		Account:       a,
		Step:          fmt.Sprintf("Remove @AGENTS.md import from person-owned %s", cleanPath),
		Command: contract.HandoverCommand{
			Argv:    []string{"editor", cleanPath},
			Display: fmt.Sprintf("Edit %s and remove %s", cleanPath, linesSummary),
		},
		Why: ReasonRemoveParentImport,
		Verify: contract.HandoverVerify{
			Argv: []string{cmdWskit, cmdDoctor},
		},
		Undo:   &undo,
		Probe:  &contract.Probe{Argv: []string{cmdWskit, cmdDoctor}},
		Status: contract.HandoverOpen,
	}

	return GuidedStep{
		ID:            "person-owned-claude-md-" + strconv.Itoa(len(matches)),
		Title:         fmt.Sprintf("Remove @AGENTS.md import from person-owned %s", cleanPath),
		OS:            normOS,
		Machine:       m,
		Account:       a,
		Why:           ReasonRemoveParentImport,
		ExactValue:    exactVal,
		NumberedSteps: numbered,
		VerifySteps:   verify,
		UndoSteps:     undoSteps,
		Screenshots: []ScreenshotRef{
			{
				Path:    screenshotPath,
				OS:      normOS,
				AltText: "Claude Code worktree session loading workspace AGENTS.md without an external-imports prompt after removing parent @AGENTS.md import",
				Status:  screenshotStatusPendingTSK049,
			},
		},
		Handover: handover,
	}
}

// FormatHandoverText renders step in the kit's standard HAND-OVER block format
// (AGENTS.md section 6 and SPC-001) followed by numbered steps, exact value,
// verify, undo and screenshot references.
func FormatHandoverText(step GuidedStep) string {
	lines := []string{
		"HAND-OVER",
		"  Machine:  " + step.Handover.Machine,
		"  Account:  " + step.Handover.Account,
		"  Step:     " + step.Handover.Step,
		"  Command:  " + step.Handover.Command.Display,
		"  Why:      " + step.Handover.Why,
		"  Value:    " + step.ExactValue,
		"  Verify:   " + strings.Join(step.Handover.Verify.Argv, " "),
	}
	if step.Handover.Undo != nil {
		lines = append(lines, "  Undo:     "+*step.Handover.Undo)
	}
	if len(step.NumberedSteps) > 0 {
		lines = append(lines, "  Steps:")
		for i, s := range step.NumberedSteps {
			lines = append(lines, "    "+strconv.Itoa(i+1)+". "+s)
		}
	}
	if len(step.VerifySteps) > 0 {
		lines = append(lines, "  Verification:")
		for i, s := range step.VerifySteps {
			lines = append(lines, "    "+strconv.Itoa(i+1)+". "+s)
		}
	}
	if len(step.UndoSteps) > 0 {
		lines = append(lines, "  Undo steps:")
		for i, s := range step.UndoSteps {
			lines = append(lines, "    "+strconv.Itoa(i+1)+". "+s)
		}
	}
	if len(step.Screenshots) > 0 {
		lines = append(lines, "  Screenshots:")
		for _, sc := range step.Screenshots {
			lines = append(lines, "    - "+sc.Path+" ("+sc.Status+"): "+sc.AltText)
		}
	}
	return strings.Join(lines, "\n") + "\n"
}
