package agentsettings_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func loadDoctorFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "doctor", name)) //nolint:gosec // static test fixture name
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func TestDoctorCleanMultiHomeFixtures(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		osName     string
		profileRel string
	}{
		{name: "linux", osName: agentsettings.OSLinux, profileRel: ".config/orca/claude-profiles"},
		{name: "macos", osName: agentsettings.OSMacOS, profileRel: "Library/Application Support/orca/claude-profiles"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			base := t.TempDir()
			home := filepath.Join(base, "account")
			codeRoot := filepath.Join(base, "work")

			configured := loadDoctorFixture(t, "settings-configured.json")
			mustWriteFile(t, filepath.Join(home, ".claude", "settings.json"), configured, 0o600)
			mustWriteFile(t, filepath.Join(home, filepath.FromSlash(tc.profileRel), "work", "home", "settings.json"), configured, 0o600)
			mustWriteFile(t, filepath.Join(codeRoot, "CLAUDE.md"), loadDoctorFixture(t, "claude-md-clean.md"), 0o600)

			rep, err := agentsettings.CheckDoctor(ctx, agentsettings.DoctorOptions{
				Discovery: agentsettings.DiscoveryOptions{
					OS:        tc.osName,
					HomeDir:   home,
					CodeRoots: []string{codeRoot},
				},
			})
			if err != nil {
				t.Fatalf("CheckDoctor: %v", err)
			}
			if !rep.OK() || rep.HasFindings() {
				t.Fatalf("clean fixture reported unexpected findings: %+v", rep.Findings)
			}
			if len(rep.HomesChecked) != 2 {
				t.Fatalf("HomesChecked = %v, want 2 homes", rep.HomesChecked)
			}
			if len(rep.CheckResults()) < 3 {
				t.Fatalf("CheckResults = %+v, want passing checks for homes and CLAUDE.md", rep.CheckResults())
			}
		})
	}
}

func TestDoctorReportsMissingWrongAndInvalidHomesAndParentImports(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := t.TempDir()
	home := filepath.Join(base, "account")
	codeRoot := filepath.Join(base, "code")
	workspaceRoot := filepath.Join(base, "workspace")

	// Home 1: default ~/.claude has settings.json missing the instructionFiles option.
	defaultSettings := filepath.Join(home, ".claude", "settings.json")
	mustWriteFile(t, defaultSettings, loadDoctorFixture(t, "settings-missing-route.json"), 0o600)

	// Home 2: profile with no settings.json at all.
	profileEmptyHome := filepath.Join(home, ".config/orca/claude-profiles/empty/home")
	mustMkdirAll(t, profileEmptyHome)
	profileEmptySettings := filepath.Join(profileEmptyHome, "settings.json")

	// Home 3: profile with wrong route value.
	profileWrongSettings := filepath.Join(home, ".config/orca/claude-profiles/wrong/home/settings.json")
	mustWriteFile(t, profileWrongSettings, loadDoctorFixture(t, "settings-wrong-route.json"), 0o600)

	// Home 4: profile with invalid JSON.
	profileInvalidSettings := filepath.Join(home, ".config/orca/claude-profiles/broken/home/settings.json")
	mustWriteFile(t, profileInvalidSettings, []byte("{corrupt"), 0o600)

	// Managed parent CLAUDE.md with @AGENTS.md import.
	managedClaudeMD := filepath.Join(codeRoot, "CLAUDE.md")
	mustWriteFile(t, managedClaudeMD, loadDoctorFixture(t, "claude-md-with-import.md"), 0o600)

	// Person-owned parent CLAUDE.md with @AGENTS.md import.
	personClaudeMD := filepath.Join(workspaceRoot, "CLAUDE.md")
	mustWriteFile(t, personClaudeMD, loadDoctorFixture(t, "claude-md-person-owned.md"), 0o600)

	// Project-scope .claude/settings.json mistakenly setting instructionFiles.
	projSettings := filepath.Join(codeRoot, "sample-repo", ".claude", "settings.json")
	mustWriteFile(t, projSettings, loadDoctorFixture(t, "settings-configured.json"), 0o600)

	rep, err := agentsettings.CheckDoctor(ctx, agentsettings.DoctorOptions{
		Discovery: agentsettings.DiscoveryOptions{
			OS:             agentsettings.OSLinux,
			HomeDir:        home,
			CodeRoots:      []string{codeRoot},
			WorkspaceRoots: []string{workspaceRoot},
		},
		Machine: "acme-ws-001",
		Account: "agent-01",
	})
	if err != nil {
		t.Fatalf("CheckDoctor: %v", err)
	}
	if rep.OK() {
		t.Fatalf("expected doctor failure on broken fixture, got OK")
	}

	byPath := make(map[string]agentsettings.DoctorFinding, len(rep.Findings))
	for _, f := range rep.Findings {
		byPath[f.Path] = f
		if f.Fix == "" {
			t.Errorf("finding %s (%s) has empty Fix", f.Code, f.Path)
		}
	}

	wantCodes := map[string]agentsettings.FindingCode{
		defaultSettings:        agentsettings.FindingMissingClaudeRoute,
		profileEmptySettings:   agentsettings.FindingMissingClaudeRoute,
		profileWrongSettings:   agentsettings.FindingWrongClaudeRoute,
		profileInvalidSettings: agentsettings.FindingInvalidClaudeSettings,
		managedClaudeMD:        agentsettings.FindingParentClaudeMDImport,
		personClaudeMD:         agentsettings.FindingParentClaudeMDImport,
		projSettings:           agentsettings.FindingProjectScopeOption,
	}
	for path, wantCode := range wantCodes {
		got, ok := byPath[path]
		if !ok {
			t.Errorf("missing expected finding for %s (want %s); got findings=%+v", path, wantCode, rep.Findings)
			continue
		}
		if got.Code != wantCode {
			t.Errorf("finding for %s: code = %s, want %s", path, got.Code, wantCode)
		}
	}

	if byPath[managedClaudeMD].PersonOwned {
		t.Errorf("managed CLAUDE.md unexpectedly marked PersonOwned")
	}
	if !byPath[personClaudeMD].PersonOwned || byPath[personClaudeMD].GuidedStep == nil {
		t.Errorf("person-owned CLAUDE.md finding should have PersonOwned=true and GuidedStep: %+v", byPath[personClaudeMD])
	}
	if byPath[projSettings].Severity != agentsettings.SeverityWarn {
		t.Errorf("project-scope warning severity = %q, want warn", byPath[projSettings].Severity)
	}
	if !strings.Contains(byPath[projSettings].Message, "ignores") {
		t.Errorf("project-scope message should explain Claude Code ignores project scope: %q", byPath[projSettings].Message)
	}
}

func TestDoctorReportsAbsentDefaultClaudeHomeAndSymlink(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := t.TempDir()
	home := filepath.Join(base, "fresh-home")
	work := filepath.Join(base, "work")
	mustMkdirAll(t, home)
	mustMkdirAll(t, work)

	// Symlink parent CLAUDE.md must be refused and reported, never followed.
	realFile := filepath.Join(base, "external.md")
	mustWriteFile(t, realFile, []byte("@AGENTS.md\n"), 0o600)
	if err := os.Symlink(realFile, filepath.Join(work, "CLAUDE.md")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	rep, err := agentsettings.CheckDoctor(ctx, agentsettings.DoctorOptions{
		Discovery: agentsettings.DiscoveryOptions{
			OS:             agentsettings.OSLinux,
			HomeDir:        home,
			WorkspaceRoots: []string{work},
		},
	})
	if err != nil {
		t.Fatalf("CheckDoctor: %v", err)
	}
	if rep.OK() {
		t.Fatalf("expected failure for absent ~/.claude and symlink CLAUDE.md")
	}

	var sawMissingHome, sawSymlink bool
	for _, f := range rep.Findings {
		if f.Code == agentsettings.FindingMissingClaudeRoute && f.Path == filepath.Join(home, ".claude", "settings.json") {
			sawMissingHome = true
		}
		if f.Code == agentsettings.FindingSymlinkRefused && f.Path == filepath.Join(work, "CLAUDE.md") {
			sawSymlink = true
		}
	}
	if !sawMissingHome {
		t.Errorf("expected FindingMissingClaudeRoute for absent ~/.claude; findings=%+v", rep.Findings)
	}
	if !sawSymlink {
		t.Errorf("expected FindingSymlinkRefused for symlink CLAUDE.md; findings=%+v", rep.Findings)
	}
}

func TestDoctorAndUnitDoNotEchoRawSettingValues(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := t.TempDir()
	home := filepath.Join(base, "account")
	codeRoot := filepath.Join(base, "code")

	const userSentinel = "user-private-sentinel-98765"
	const projectSentinel = "project-private-sentinel-54321"

	userPayload := `{"pluginConfigs":{"cc-plugin-agents-md@builtin":{"options":{"instructionFiles":"` + userSentinel + `"}}}}` + "\n"
	projPayload := `{"pluginConfigs":{"cc-plugin-agents-md@builtin":{"options":{"instructionFiles":"` + projectSentinel + `"}}}}` + "\n"

	mustWriteFile(t, filepath.Join(home, ".claude", "settings.json"), []byte(userPayload), 0o600)
	mustWriteFile(t, filepath.Join(codeRoot, "demo-repo", ".claude", "settings.json"), []byte(projPayload), 0o600)

	disc := agentsettings.DiscoveryOptions{
		OS:        agentsettings.OSLinux,
		HomeDir:   home,
		CodeRoots: []string{codeRoot},
	}

	rep, err := agentsettings.CheckDoctor(ctx, agentsettings.DoctorOptions{Discovery: disc})
	if err != nil {
		t.Fatalf("CheckDoctor: %v", err)
	}
	if rep.OK() {
		t.Fatal("expected doctor to report failing user-home finding")
	}
	rawDoctor, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal doctor report: %v", err)
	}
	if strings.Contains(string(rawDoctor), userSentinel) || strings.Contains(string(rawDoctor), projectSentinel) {
		t.Fatalf("doctor report echoed raw local instructionFiles value:\n%s", rawDoctor)
	}

	u := agentsettings.New(agentsettings.Options{Discovery: disc})
	verifyRes, err := u.Verify(ctx, contract.Plan{Unit: contract.UnitAgentSettings})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	rawVerify, err := json.Marshal(verifyRes)
	if err != nil {
		t.Fatalf("marshal verify result: %v", err)
	}
	if strings.Contains(string(rawVerify), userSentinel) || strings.Contains(string(rawVerify), projectSentinel) {
		t.Fatalf("Verify output echoed raw local instructionFiles value:\n%s", rawVerify)
	}

	st, err := u.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	rawStatus, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if strings.Contains(string(rawStatus), userSentinel) || strings.Contains(string(rawStatus), projectSentinel) {
		t.Fatalf("Status output echoed raw local instructionFiles value:\n%s", rawStatus)
	}
}
