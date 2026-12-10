package agentsettings

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// FindingCode identifies one machine-readable doctor finding kind owned by
// the agent-settings unit.
type FindingCode string

// Doctor finding codes owned by agent-settings (EPC-009 / EPC-022).
const (
	FindingMissingClaudeRoute    FindingCode = "missing-claude-instructions-route"
	FindingWrongClaudeRoute      FindingCode = "wrong-claude-instructions-route"
	FindingInvalidClaudeSettings FindingCode = "invalid-claude-settings"
	FindingParentClaudeMDImport  FindingCode = "parent-claude-md-agents-import"
	FindingProjectScopeOption    FindingCode = "project-scope-instruction-files-ignored"
	FindingSymlinkRefused        FindingCode = "symlink-target-refused"
)

// FindingSeverity classifies a doctor finding as a failure or warning.
type FindingSeverity string

// Doctor finding severities.
const (
	SeverityFail FindingSeverity = "fail"
	SeverityWarn FindingSeverity = "warn"
)

// DoctorOptions configures a read-only doctor check for agent-settings.
type DoctorOptions struct {
	Discovery           DiscoveryOptions
	PersonOwnedClaudeMD []string
	Machine             string
	Account             string
	// WantRoute overrides the expected instructionFiles value. Empty uses the
	// default from registry/presets.toml ("claude-md-and-agents-md").
	WantRoute string
}

// DoctorFinding is one read-only issue reported by the doctor with its fix.
type DoctorFinding struct {
	Code          FindingCode           `json:"code"`
	Severity      FindingSeverity       `json:"severity"`
	Check         contract.CheckName    `json:"check"`
	Path          string                `json:"path"`
	Message       string                `json:"message"`
	Fix           string                `json:"fix"`
	PersonOwned   bool                  `json:"person_owned,omitempty"`
	ImportMatches []ClaudeMDImportMatch `json:"import_matches,omitempty"`
	GuidedStep    *GuidedStep           `json:"guided_step,omitempty"`
}

// DoctorReport is the read-only output of CheckDoctor.
type DoctorReport struct {
	Unit                   contract.UnitID        `json:"unit"`
	HomesChecked           []string               `json:"homes_checked"`
	ParentClaudeMDsChecked []string               `json:"parent_claude_mds_checked"`
	Findings               []DoctorFinding        `json:"findings"`
	Checks                 []contract.CheckResult `json:"checks"`
}

// OK reports whether the doctor found no failing findings.
func (r DoctorReport) OK() bool {
	for _, f := range r.Findings {
		if f.Severity == SeverityFail {
			return false
		}
	}
	return true
}

// HasFindings reports whether any finding (failure or warning) was recorded.
func (r DoctorReport) HasFindings() bool {
	return len(r.Findings) > 0
}

// CheckResults returns a copy of the contract.CheckResult rows for integration
// with the doctor unit (EPC-022).
func (r DoctorReport) CheckResults() []contract.CheckResult {
	return slices.Clone(r.Checks)
}

// CheckDoctor performs the read-only agent-settings checks (TSK-051 AC-2 and
// AC-5):
//  1. Every user-scope Claude config home sets
//     pluginConfigs.cc-plugin-agents-md@builtin.options.instructionFiles to
//     claude-md-and-agents-md.
//  2. No parent CLAUDE.md in a configured code root or workspace root imports
//     @AGENTS.md (reporting both managed and person-owned files until removed).
//  3. No project-scope .claude/settings*.json under configured code or
//     workspace roots relies on instructionFiles (which Claude Code ignores
//     at project scope).
func CheckDoctor(ctx context.Context, opts DoctorOptions) (DoctorReport, error) {
	if err := ctx.Err(); err != nil {
		return DoctorReport{}, fmt.Errorf("agent-settings doctor: %w", err)
	}
	wantRoute := strings.TrimSpace(opts.WantRoute)
	if wantRoute == "" {
		defs, err := LoadDefaults()
		if err != nil {
			return DoctorReport{}, err
		}
		wantRoute = defs.ClaudeInstructionsRoute
	}
	if !validClaudeRoute(wantRoute) {
		return DoctorReport{}, fmt.Errorf("%w: want route %q", ErrInvalidConfig, wantRoute)
	}

	report := DoctorReport{
		Unit:                   contract.UnitAgentSettings,
		HomesChecked:           []string{},
		ParentClaudeMDsChecked: []string{},
		Findings:               []DoctorFinding{},
		Checks:                 []contract.CheckResult{},
	}

	if wantRoute != RouteOff {
		if err := checkDoctorClaudeHomes(ctx, opts, wantRoute, &report); err != nil {
			return DoctorReport{}, err
		}
	}
	if err := checkDoctorParentClaudeMDs(ctx, opts, &report); err != nil {
		return DoctorReport{}, err
	}
	if err := checkDoctorProjectScopeOptions(ctx, opts, &report); err != nil {
		return DoctorReport{}, err
	}

	return report, nil
}

func checkDoctorClaudeHomes(ctx context.Context, opts DoctorOptions, wantRoute string, report *DoctorReport) error {
	homes, err := DiscoverClaudeHomes(opts.Discovery)
	if err != nil {
		return err
	}
	for _, home := range homes {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("doctor claude home %q: %w", home.Dir, err)
		}
		report.HomesChecked = append(report.HomesChecked, home.Dir)
		diskPath := resolveDiskPath(opts.Discovery.Root, home.SettingsPath)
		snap, err := readRegularFileNoFollow(diskPath)
		if err != nil {
			if errors.Is(err, ErrSymlinkTarget) {
				f := DoctorFinding{
					Code:     FindingSymlinkRefused,
					Severity: SeverityFail,
					Check:    CheckClaudeInstructionsRoute,
					Path:     home.SettingsPath,
					Message:  fmt.Sprintf("Claude settings file %s is a symbolic link and was refused", home.SettingsPath),
					Fix:      fmt.Sprintf("Replace the symlink at %s with a regular user-scope settings.json file and run `wskit agent-settings apply`.", home.SettingsPath),
				}
				report.Findings = append(report.Findings, f)
				report.Checks = append(report.Checks, contract.CheckResult{
					Name:   CheckClaudeInstructionsRoute,
					OK:     false,
					Detail: f.Message,
				})
				continue
			}
			return err
		}
		if !snap.Exists {
			f := DoctorFinding{
				Code:     FindingMissingClaudeRoute,
				Severity: SeverityFail,
				Check:    CheckClaudeInstructionsRoute,
				Path:     home.SettingsPath,
				Message:  fmt.Sprintf("Claude config home %s has no settings.json with %s = %q", home.Dir, ClaudeInstructionFilesPath, wantRoute),
				Fix:      fmt.Sprintf("Run `wskit agent-settings apply` (or set %s = %q in %s at user scope).", ClaudeInstructionFilesPath, wantRoute, home.SettingsPath),
			}
			report.Findings = append(report.Findings, f)
			report.Checks = append(report.Checks, contract.CheckResult{
				Name:   CheckClaudeInstructionsRoute,
				OK:     false,
				Detail: f.Message,
			})
			continue
		}
		got, present, parseErr := ReadInstructionFilesOption(snap.Data)
		if parseErr != nil {
			f := DoctorFinding{
				Code:     FindingInvalidClaudeSettings,
				Severity: SeverityFail,
				Check:    CheckClaudeInstructionsRoute,
				Path:     home.SettingsPath,
				Message:  fmt.Sprintf("Claude settings file %s could not be read for %s: %v", home.SettingsPath, ClaudeInstructionFilesPath, parseErr),
				Fix:      fmt.Sprintf("Repair the JSON structure in %s so %s can be set to %q, then rerun `wskit agent-settings apply`.", home.SettingsPath, ClaudeInstructionFilesPath, wantRoute),
			}
			report.Findings = append(report.Findings, f)
			report.Checks = append(report.Checks, contract.CheckResult{
				Name:   CheckClaudeInstructionsRoute,
				OK:     false,
				Detail: f.Message,
			})
			continue
		}
		if !present {
			f := DoctorFinding{
				Code:     FindingMissingClaudeRoute,
				Severity: SeverityFail,
				Check:    CheckClaudeInstructionsRoute,
				Path:     home.SettingsPath,
				Message:  fmt.Sprintf("Claude config home %s is missing %s = %q", home.Dir, ClaudeInstructionFilesPath, wantRoute),
				Fix:      fmt.Sprintf("Run `wskit agent-settings apply` (or set %s = %q in %s at user scope).", ClaudeInstructionFilesPath, wantRoute, home.SettingsPath),
			}
			report.Findings = append(report.Findings, f)
			report.Checks = append(report.Checks, contract.CheckResult{
				Name:   CheckClaudeInstructionsRoute,
				OK:     false,
				Detail: f.Message,
			})
			continue
		}
		if got != wantRoute {
			f := DoctorFinding{
				Code:     FindingWrongClaudeRoute,
				Severity: SeverityFail,
				Check:    CheckClaudeInstructionsRoute,
				Path:     home.SettingsPath,
				Message:  fmt.Sprintf("Claude config home %s has a non-matching value for %s (want %q)", home.Dir, ClaudeInstructionFilesPath, wantRoute),
				Fix:      fmt.Sprintf("Run `wskit agent-settings apply` (or update %s to %q in %s at user scope).", ClaudeInstructionFilesPath, wantRoute, home.SettingsPath),
			}
			report.Findings = append(report.Findings, f)
			report.Checks = append(report.Checks, contract.CheckResult{
				Name:   CheckClaudeInstructionsRoute,
				OK:     false,
				Detail: f.Message,
			})
			continue
		}
		report.Checks = append(report.Checks, contract.CheckResult{
			Name:   CheckClaudeInstructionsRoute,
			OK:     true,
			Detail: fmt.Sprintf("%s sets %s = %q", home.SettingsPath, ClaudeInstructionFilesPath, wantRoute),
		})
	}
	return nil
}

func checkDoctorParentClaudeMDs(ctx context.Context, opts DoctorOptions, report *DoctorReport) error {
	personOwned := makePersonOwnedSet(opts.PersonOwnedClaudeMD)
	paths := DiscoverParentClaudeMDs(opts.Discovery.CodeRoots, opts.Discovery.WorkspaceRoots)
	for _, claudeMD := range paths {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("doctor parent CLAUDE.md %q: %w", claudeMD, err)
		}
		report.ParentClaudeMDsChecked = append(report.ParentClaudeMDsChecked, claudeMD)
		diskPath := resolveDiskPath(opts.Discovery.Root, claudeMD)
		snap, err := readRegularFileNoFollow(diskPath)
		if err != nil {
			if errors.Is(err, ErrSymlinkTarget) {
				f := DoctorFinding{
					Code:     FindingSymlinkRefused,
					Severity: SeverityFail,
					Check:    CheckParentClaudeMDImport,
					Path:     claudeMD,
					Message:  fmt.Sprintf("Parent %s is a symbolic link and was refused", claudeMD),
					Fix:      fmt.Sprintf("Inspect the symbolic link at %s and replace it with a regular file if appropriate.", claudeMD),
				}
				report.Findings = append(report.Findings, f)
				report.Checks = append(report.Checks, contract.CheckResult{
					Name:   CheckParentClaudeMDImport,
					OK:     false,
					Detail: f.Message,
				})
				continue
			}
			return err
		}
		if !snap.Exists {
			report.Checks = append(report.Checks, contract.CheckResult{
				Name:   CheckParentClaudeMDImport,
				OK:     true,
				Detail: fmt.Sprintf("%s not present", claudeMD),
			})
			continue
		}
		matches := FindAgentsMDImports(snap.Data)
		if len(matches) == 0 {
			report.Checks = append(report.Checks, contract.CheckResult{
				Name:   CheckParentClaudeMDImport,
				OK:     true,
				Detail: fmt.Sprintf("%s has no @AGENTS.md import", claudeMD),
			})
			continue
		}
		owned := personOwned[filepath.Clean(claudeMD)] || HasPersonOwnerMarker(snap.Data)
		lineNums := make([]string, 0, len(matches))
		for _, m := range matches {
			lineNums = append(lineNums, fmt.Sprintf("line %d (%q)", m.LineNumber, m.Line))
		}
		var fix string
		var step *GuidedStep
		if owned {
			gs := PersonOwnedClaudeMDGuidedStep(opts.Discovery.OS, opts.Machine, opts.Account, claudeMD, matches)
			step = &gs
			fix = fmt.Sprintf("Person-owned file (wskit never edits it): remove %s from %s, then rerun `wskit doctor`.", strings.Join(lineNums, ", "), claudeMD)
		} else {
			fix = fmt.Sprintf("Run `wskit agent-settings apply` to back up %s and remove %s.", claudeMD, strings.Join(lineNums, ", "))
		}
		f := DoctorFinding{
			Code:          FindingParentClaudeMDImport,
			Severity:      SeverityFail,
			Check:         CheckParentClaudeMDImport,
			Path:          claudeMD,
			Message:       fmt.Sprintf("Parent %s imports @AGENTS.md at %s, which triggers Claude Code's external-imports prompt in child worktrees", claudeMD, strings.Join(lineNums, ", ")),
			Fix:           fix,
			PersonOwned:   owned,
			ImportMatches: matches,
			GuidedStep:    step,
		}
		report.Findings = append(report.Findings, f)
		report.Checks = append(report.Checks, contract.CheckResult{
			Name:   CheckParentClaudeMDImport,
			OK:     false,
			Detail: f.Message,
		})
	}
	return nil
}

// checkDoctorProjectScopeOptions inspects project-scope .claude/settings.json
// and .claude/settings.local.json files directly under configured code and
// workspace roots (and their immediate child repositories) and warns if any
// sets instructionFiles, because Claude Code ignores that option at project
// scope.
func checkDoctorProjectScopeOptions(ctx context.Context, opts DoctorOptions, report *DoctorReport) error {
	roots := combineRoots(opts.Discovery.CodeRoots, opts.Discovery.WorkspaceRoots)
	defaultUserHome := ""
	if opts.Discovery.HomeDir != "" {
		defaultUserHome = filepath.Clean(filepath.Join(opts.Discovery.HomeDir, ClaudeDirName))
	}

	var candidateDirs []string
	for _, r := range roots {
		candidateDirs = append(candidateDirs, filepath.Join(r, ClaudeDirName))
		diskRoot := resolveDiskPath(opts.Discovery.Root, r)
		entries, err := os.ReadDir(diskRoot)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if ent.Type()&os.ModeSymlink != 0 || !ent.IsDir() || ent.Name() == ClaudeDirName {
				continue
			}
			candidateDirs = append(candidateDirs, filepath.Join(r, ent.Name(), ClaudeDirName))
		}
	}
	slices.Sort(candidateDirs)
	candidateDirs = slices.Compact(candidateDirs)

	for _, claudeDir := range candidateDirs {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("doctor project-scope check %q: %w", claudeDir, err)
		}
		if defaultUserHome != "" && filepath.Clean(claudeDir) == defaultUserHome {
			continue
		}
		for _, name := range []string{ClaudeSettingsFilename, ClaudeLocalSettingsFilename} {
			logical := filepath.Join(claudeDir, name)
			disk := resolveDiskPath(opts.Discovery.Root, logical)
			snap, err := readRegularFileNoFollow(disk)
			if err != nil || !snap.Exists || len(snap.Data) == 0 {
				continue
			}
			_, present, parseErr := ReadInstructionFilesOption(snap.Data)
			if parseErr != nil || !present {
				continue
			}
			f := DoctorFinding{
				Code:     FindingProjectScopeOption,
				Severity: SeverityWarn,
				Check:    CheckProjectScopeOption,
				Path:     logical,
				Message:  fmt.Sprintf("Project-scope %s sets %s, which Claude Code ignores at project scope", logical, ClaudeInstructionFilesPath),
				Fix:      fmt.Sprintf("Remove %s from project-scope %s and keep it at user scope via `wskit agent-settings apply`.", ClaudeInstructionFilesPath, logical),
			}
			report.Findings = append(report.Findings, f)
			report.Checks = append(report.Checks, contract.CheckResult{
				Name:   CheckProjectScopeOption,
				OK:     false,
				Detail: f.Message,
			})
		}
	}
	return nil
}

func makePersonOwnedSet(paths []string) map[string]bool {
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			set[filepath.Clean(trimmed)] = true
		}
	}
	return set
}
