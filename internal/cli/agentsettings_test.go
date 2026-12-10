package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func TestCLIAgentSettingsEndToEndPreviewApplyDoctorVerifyRevert(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	home := filepath.Join(base, "account")
	stateDir := filepath.Join(base, "state")
	codeRoot := filepath.Join(base, "code")
	workRoot := filepath.Join(base, "work")

	defaultSettingsPath := filepath.Join(home, ".claude", "settings.json")
	profileHome := filepath.Join(home, ".config/orca/claude-profiles/work/home")
	profileSettingsPath := filepath.Join(profileHome, "settings.json")
	managedClaudeMD := filepath.Join(codeRoot, "CLAUDE.md")
	personClaudeMD := filepath.Join(workRoot, "CLAUDE.md")
	projSettingsPath := filepath.Join(codeRoot, "sample-repo", ".claude", "settings.json")

	const userSentinel = "cli-private-user-sentinel-777"
	const projSentinel = "cli-private-proj-sentinel-888"

	origDefaultSettings := []byte(`{"model":"sonnet","pluginConfigs":{"cc-plugin-agents-md@builtin":{"options":{"instructionFiles":"` + userSentinel + `"}}}}` + "\n")
	origManagedMD := []byte(strings.Join([]string{"# Managed code root", "", "@AGENTS.md", "", "Keep this.", ""}, "\n"))
	origPersonMD := []byte(strings.Join([]string{"# Person root", "@AGENTS.md", "Keep personal notes.", ""}, "\n"))
	origProjSettings := []byte(`{"pluginConfigs":{"cc-plugin-agents-md@builtin":{"options":{"instructionFiles":"` + projSentinel + `"}}}}` + "\n")

	for _, dir := range []string{filepath.Dir(defaultSettingsPath), profileHome, codeRoot, workRoot, filepath.Dir(projSettingsPath)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %q: %v", dir, err)
		}
	}
	if err := os.WriteFile(defaultSettingsPath, origDefaultSettings, 0o600); err != nil {
		t.Fatalf("write default settings: %v", err)
	}
	if err := os.WriteFile(managedClaudeMD, origManagedMD, 0o600); err != nil {
		t.Fatalf("write managed CLAUDE.md: %v", err)
	}
	if err := os.WriteFile(personClaudeMD, origPersonMD, 0o600); err != nil {
		t.Fatalf("write person CLAUDE.md: %v", err)
	}
	if err := os.WriteFile(projSettingsPath, origProjSettings, 0o600); err != nil {
		t.Fatalf("write project settings: %v", err)
	}

	cfgPath := filepath.Join(base, "machine.toml")
	cfgContent := strings.Join([]string{
		`[identity]`,
		`machine_hostname = "acme-ws-001"`,
		``,
		`[accounts]`,
		`agent = "agent-01"`,
		``,
		`[agent_settings]`,
		`claude_instructions_route = "claude-md-and-agents-md"`,
		`claude_remove_parent_agents_import = true`,
		`code_roots = [` + quoteTOML(codeRoot) + `]`,
		`workspace_roots = [` + quoteTOML(workRoot) + `]`,
		`person_owned_claude_md = [` + quoteTOML(personClaudeMD) + `]`,
		``,
	}, "\n")
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	env := map[string]string{
		envHome:          home,
		envWskitOS:       agentsettings.OSLinux,
		envWskitStateDir: stateDir,
	}

	// 1. `wskit doctor` before apply exits 6 (drift), reports findings with fixes, and does not echo raw sentinels.
	docBefore := executeWithEnv(t, env, "doctor", "--config", cfgPath)
	if ExitCodeFor(docBefore.err) != contract.ExitDriftFound {
		t.Fatalf("doctor before apply: exit=%d err=%v stdout=%s", ExitCodeFor(docBefore.err), docBefore.err, docBefore.stdout)
	}
	if strings.Contains(docBefore.stdout, userSentinel) || strings.Contains(docBefore.stdout, projSentinel) {
		t.Fatalf("doctor stdout leaked raw instructionFiles sentinel:\n%s", docBefore.stdout)
	}
	for _, want := range []string{"wrong-claude-instructions-route", "missing-claude-instructions-route", "parent-claude-md-agents-import", "project-scope-instruction-files-ignored", "HAND-OVER"} {
		if !strings.Contains(docBefore.stdout, want) {
			t.Errorf("doctor output missing %q:\n%s", want, docBefore.stdout)
		}
	}

	// 2. `wskit plan --unit agent-settings` shows reasons, line-level diff preview, person-owned hand-over and guided steps.
	planPlain := executeWithEnv(t, env, "plan", "--unit", "agent-settings", "--config", cfgPath)
	if planPlain.err != nil {
		t.Fatalf("plan --unit agent-settings: err=%v stderr=%s", planPlain.err, planPlain.stderr)
	}
	for _, want := range []string{
		string(agentsettings.ConfigClaudeInstructionsRoute),
		"default",
		"-@AGENTS.md",
		"HAND-OVER",
		personClaudeMD,
		"Codex",
		"trust_level",
	} {
		if !strings.Contains(planPlain.stdout, want) {
			t.Errorf("plan stdout missing %q:\n%s", want, planPlain.stdout)
		}
	}

	// 2b. `wskit agent-settings plan --json` conforms to plan.schema.json on stdout and event.schema.json lines on stderr.
	planJSON := executeWithEnv(t, env, "agent-settings", "plan", "--config", cfgPath, "--json")
	if planJSON.err != nil {
		t.Fatalf("agent-settings plan --json: err=%v stderr=%s", planJSON.err, planJSON.stderr)
	}
	validateJSON(t, compileSchema(t, "plan"), []byte(planJSON.stdout))
	eventSchema := compileSchema(t, "event")
	eventLines := strings.Split(strings.TrimSpace(planJSON.stderr), "\n")
	if len(eventLines) < 5 {
		t.Fatalf("expected StepPlan JSONL events on stderr, got %q", planJSON.stderr)
	}
	for _, line := range eventLines {
		validateJSON(t, eventSchema, []byte(line))
	}

	// 3. `wskit setup --unit agent-settings` WITHOUT --apply previews only and mutates nothing.
	setupPreview := executeWithEnv(t, env, "setup", "--unit", "agent-settings", "--config", cfgPath)
	if setupPreview.err != nil {
		t.Fatalf("setup preview: err=%v", setupPreview.err)
	}
	if !strings.Contains(setupPreview.stdout, "Preview only") {
		t.Fatalf("setup without --apply should state preview only:\n%s", setupPreview.stdout)
	}
	if _, err := os.Stat(profileSettingsPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("preview created profile settings.json unexpectedly (err=%v)", err)
	}

	// 4. `wskit setup --unit agent-settings --apply` applies, verifies, records receipt and emits full hand-overs.
	setupApply := executeWithEnv(t, env, "setup", "--unit", "agent-settings", "--config", cfgPath, "--apply")
	if setupApply.err != nil {
		t.Fatalf("setup --apply: err=%v stderr=%s", setupApply.err, setupApply.stderr)
	}
	if !strings.Contains(setupApply.stdout, "HAND-OVER") || !strings.Contains(setupApply.stdout, personClaudeMD) {
		t.Fatalf("setup --apply stdout missing hand-over:\n%s", setupApply.stdout)
	}
	// Every user-scope Claude home now sets claude-md-and-agents-md.
	for _, p := range []string{defaultSettingsPath, profileSettingsPath} {
		raw, err := os.ReadFile(p) //nolint:gosec // test temp dir
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		val, present, err := agentsettings.ReadInstructionFilesOption(raw)
		if err != nil || !present || val != agentsettings.RouteClaudeMDAndAgentsMD {
			t.Fatalf("%s: got (%q, %v, %v), want claude-md-and-agents-md", p, val, present, err)
		}
	}
	// Managed parent CLAUDE.md had @AGENTS.md removed; person-owned and project settings untouched.
	gotManaged, err := os.ReadFile(managedClaudeMD) //nolint:gosec // test temp dir
	if err != nil || strings.Contains(string(gotManaged), "@AGENTS.md") || !strings.Contains(string(gotManaged), "Keep this.") {
		t.Fatalf("managed CLAUDE.md after apply = %q (err=%v)", gotManaged, err)
	}
	gotPerson, err := os.ReadFile(personClaudeMD) //nolint:gosec // test temp dir
	if err != nil || !bytes.Equal(gotPerson, origPersonMD) {
		t.Fatalf("person-owned CLAUDE.md modified during apply: %q (err=%v)", gotPerson, err)
	}
	gotProj, err := os.ReadFile(projSettingsPath) //nolint:gosec // test temp dir
	if err != nil || !bytes.Equal(gotProj, origProjSettings) {
		t.Fatalf("project-scope settings.json modified during apply: %q (err=%v)", gotProj, err)
	}

	// 5. `wskit agent-settings verify` and `status` succeed.
	verifyRes := executeWithEnv(t, env, "agent-settings", "verify", "--config", cfgPath)
	if verifyRes.err != nil {
		t.Fatalf("agent-settings verify: err=%v stdout=%s", verifyRes.err, verifyRes.stdout)
	}
	statusRes := executeWithEnv(t, env, "agent-settings", "status", "--config", cfgPath)
	if statusRes.err != nil || !strings.Contains(statusRes.stdout, "applied: true") {
		t.Fatalf("agent-settings status: err=%v stdout=%s", statusRes.err, statusRes.stdout)
	}

	// 6. `wskit doctor` still reports person-owned CLAUDE.md until removed manually; passes once removed.
	docMid := executeWithEnv(t, env, "doctor", "--config", cfgPath, "--json")
	if ExitCodeFor(docMid.err) != contract.ExitDriftFound {
		t.Fatalf("doctor should still exit 6 while person-owned CLAUDE.md imports @AGENTS.md: exit=%d", ExitCodeFor(docMid.err))
	}
	var docParsed doctorWire
	if err := json.Unmarshal([]byte(docMid.stdout), &docParsed); err != nil {
		t.Fatalf("decode doctor JSON: %v\n%s", err, docMid.stdout)
	}
	if err := os.WriteFile(personClaudeMD, []byte("# Person root\nKeep personal notes.\n"), 0o600); err != nil {
		t.Fatalf("manual person edit: %v", err)
	}
	docClean := executeWithEnv(t, env, "doctor", "--config", cfgPath)
	if docClean.err != nil {
		t.Fatalf("doctor after manual person removal should exit 0 (project-scope finding is warn only): err=%v stdout=%s", docClean.err, docClean.stdout)
	}

	// 7. `wskit agent-settings revert` WITHOUT --apply previews only.
	revPreview := executeWithEnv(t, env, "agent-settings", "revert", "--config", cfgPath)
	if revPreview.err != nil || !strings.Contains(revPreview.stdout, "Preview only") {
		t.Fatalf("revert preview: err=%v stdout=%s", revPreview.err, revPreview.stdout)
	}

	// 8. `wskit agent-settings revert --apply` restores every modified file byte-for-byte and removes newly created files.
	revApply := executeWithEnv(t, env, "agent-settings", "revert", "--config", cfgPath, "--apply")
	if revApply.err != nil {
		t.Fatalf("revert --apply: err=%v stderr=%s", revApply.err, revApply.stderr)
	}
	restoredDefault, err := os.ReadFile(defaultSettingsPath) //nolint:gosec // test temp dir
	if err != nil || !bytes.Equal(restoredDefault, origDefaultSettings) {
		t.Fatalf("default settings after CLI revert:\ngot:  %q\nwant: %q (err=%v)", restoredDefault, origDefaultSettings, err)
	}
	restoredManaged, err := os.ReadFile(managedClaudeMD) //nolint:gosec // test temp dir
	if err != nil || !bytes.Equal(restoredManaged, origManagedMD) {
		t.Fatalf("managed CLAUDE.md after CLI revert:\ngot:  %q\nwant: %q (err=%v)", restoredManaged, origManagedMD, err)
	}
	if _, err := os.Stat(profileSettingsPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("created profile settings.json still exists after CLI revert (err=%v)", err)
	}

	// 9. `wskit explain agent-settings --json` validates against explain.schema.json.
	expRes := executeWithEnv(t, env, "explain", "agent-settings", "--json")
	if expRes.err != nil {
		t.Fatalf("explain agent-settings --json: err=%v stderr=%s", expRes.err, expRes.stderr)
	}
	validateJSON(t, compileSchema(t, "explain"), []byte(expRes.stdout))
}

func quoteTOML(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

type cliAgentSettingsFixture struct {
	home                string
	stateDir            string
	codeRoot            string
	cfgPath             string
	defaultSettingsPath string
	profileSettingsPath string
	managedClaudeMD     string
	origDefaultSettings []byte
	origManagedMD       []byte
	env                 map[string]string
}

func newCLIAgentSettingsFixture(t *testing.T) cliAgentSettingsFixture {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "account")
	stateDir := filepath.Join(base, "state")
	codeRoot := filepath.Join(base, "code")

	defaultSettingsPath := filepath.Join(home, ".claude", "settings.json")
	profileHome := filepath.Join(home, ".config/orca/claude-profiles/work/home")
	profileSettingsPath := filepath.Join(profileHome, "settings.json")
	managedClaudeMD := filepath.Join(codeRoot, "CLAUDE.md")

	origDefaultSettings := []byte("{\"model\":\"sonnet\"}\n")
	origManagedMD := []byte(strings.Join([]string{"# Managed code root", "", "@AGENTS.md", "", "Keep this.", ""}, "\n"))

	for _, dir := range []string{filepath.Dir(defaultSettingsPath), profileHome, codeRoot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %q: %v", dir, err)
		}
	}
	if err := os.WriteFile(defaultSettingsPath, origDefaultSettings, 0o600); err != nil {
		t.Fatalf("write default settings: %v", err)
	}
	if err := os.WriteFile(managedClaudeMD, origManagedMD, 0o600); err != nil {
		t.Fatalf("write managed CLAUDE.md: %v", err)
	}

	cfgPath := filepath.Join(base, "machine.toml")
	cfgContent := strings.Join([]string{
		`[agent_settings]`,
		`claude_instructions_route = "claude-md-and-agents-md"`,
		`claude_remove_parent_agents_import = true`,
		`code_roots = [` + quoteTOML(codeRoot) + `]`,
		``,
	}, "\n")
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	return cliAgentSettingsFixture{
		home:                home,
		stateDir:            stateDir,
		codeRoot:            codeRoot,
		cfgPath:             cfgPath,
		defaultSettingsPath: defaultSettingsPath,
		profileSettingsPath: profileSettingsPath,
		managedClaudeMD:     managedClaudeMD,
		origDefaultSettings: origDefaultSettings,
		origManagedMD:       origManagedMD,
		env: map[string]string{
			envHome:          home,
			envWskitOS:       agentsettings.OSLinux,
			envWskitStateDir: stateDir,
		},
	}
}

func TestCLIApplyApprovalDigestAndStalePreviewRefusal(t *testing.T) {
	t.Parallel()
	fx := newCLIAgentSettingsFixture(t)

	// 1. Preview stages plan digest D1.
	plan1 := executeWithEnv(t, fx.env, "agent-settings", "plan", "--config", fx.cfgPath, "--json")
	if plan1.err != nil {
		t.Fatalf("plan 1: err=%v stderr=%s", plan1.err, plan1.stderr)
	}
	var wire1 planWire
	if err := json.Unmarshal([]byte(plan1.stdout), &wire1); err != nil {
		t.Fatalf("decode plan 1: %v", err)
	}
	if len(wire1.Digest) != fullDigestLen {
		t.Fatalf("expected 64-char plan digest, got %q", wire1.Digest)
	}
	short1 := shortDigest(wire1.Digest)

	// 2. Edit settings.json AFTER preview; apply without --approve-plan and with
	// stale --approve-plan must BOTH fail closed (exit 6) without mutating disk.
	editedSettings := []byte("{\"model\":\"opus\",\"userEdited\":true}\n")
	if err := os.WriteFile(fx.defaultSettingsPath, editedSettings, 0o600); err != nil {
		t.Fatalf("edit settings.json after preview: %v", err)
	}

	driftNoFlag := executeWithEnv(t, fx.env, "agent-settings", "apply", "--config", fx.cfgPath, "--apply")
	if ExitCodeFor(driftNoFlag.err) != contract.ExitDriftFound {
		t.Fatalf("apply after edit without --approve-plan: exit=%d err=%v (want exit 6)", ExitCodeFor(driftNoFlag.err), driftNoFlag.err)
	}
	driftStaleFlag := executeWithEnv(t, fx.env, "agent-settings", "apply", "--config", fx.cfgPath, "--apply", "--approve-plan", short1)
	if ExitCodeFor(driftStaleFlag.err) != contract.ExitDriftFound {
		t.Fatalf("apply after edit with stale --approve-plan: exit=%d err=%v (want exit 6)", ExitCodeFor(driftStaleFlag.err), driftStaleFlag.err)
	}
	envWithStale := map[string]string{
		envHome:             fx.home,
		envWskitOS:          agentsettings.OSLinux,
		envWskitStateDir:    fx.stateDir,
		envWskitApprovePlan: short1,
	}
	driftSetupEnv := executeWithEnv(t, envWithStale, "setup", "--unit", "agent-settings", "--config", fx.cfgPath, "--apply")
	if ExitCodeFor(driftSetupEnv.err) != contract.ExitDriftFound {
		t.Fatalf("setup --apply with stale WSKIT_APPROVE_PLAN: exit=%d err=%v (want exit 6)", ExitCodeFor(driftSetupEnv.err), driftSetupEnv.err)
	}
	// Verify user edit was untouched and profile settings.json was NOT created.
	if got, err := os.ReadFile(fx.defaultSettingsPath); err != nil || !bytes.Equal(got, editedSettings) {
		t.Fatalf("settings.json mutated after drift refusal: got=%q err=%v", got, err)
	}
	if _, err := os.Stat(fx.profileSettingsPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("profile settings.json created despite drift refusal (err=%v)", err)
	}

	// 3. Invalid approval digest formats return usage error (exit 2).
	for _, args := range [][]string{
		{"agent-settings", "apply", "--config", fx.cfgPath, "--apply", "--approve-plan", "abc"},
		{"agent-settings", "apply", "--config", fx.cfgPath, "--apply", "--approve-plan", "zzzzzzzzzzzz"},
		{"agent-settings", "apply", "--config", fx.cfgPath, "--apply", "--approve-plan", "0123456789ab", "--plan-digest", "fedcba987654"},
	} {
		bad := executeWithEnv(t, fx.env, args...)
		if ExitCodeFor(bad.err) != contract.ExitRefused {
			t.Fatalf("args %v: exit=%d err=%v (want exit 2)", args, ExitCodeFor(bad.err), bad.err)
		}
	}

	// 4. Re-preview stages digest D2 and prints --approve-plan hint; editing
	// CLAUDE.md after preview causes --plan-digest <D2> to fail closed (exit 6).
	preview2 := executeWithEnv(t, fx.env, "agent-settings", "apply", "--config", fx.cfgPath)
	if preview2.err != nil {
		t.Fatalf("preview 2: err=%v", preview2.err)
	}
	staged2, ok, err := loadLastPlan(fx.stateDir)
	if err != nil || !ok {
		t.Fatalf("load staged plan 2: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(preview2.stdout, "--approve-plan "+shortDigest(staged2.Digest)) {
		t.Fatalf("preview banner missing --approve-plan short digest:\n%s", preview2.stdout)
	}
	editedMD := []byte(strings.Join([]string{"# Edited after preview", "@AGENTS.md", "Personal note.", ""}, "\n"))
	if err := os.WriteFile(fx.managedClaudeMD, editedMD, 0o600); err != nil {
		t.Fatalf("edit CLAUDE.md after preview: %v", err)
	}
	driftMD := executeWithEnv(t, fx.env, "agent-settings", "apply", "--config", fx.cfgPath, "--apply", "--plan-digest", string(staged2.Digest))
	if ExitCodeFor(driftMD.err) != contract.ExitDriftFound {
		t.Fatalf("apply after CLAUDE.md edit: exit=%d err=%v (want exit 6)", ExitCodeFor(driftMD.err), driftMD.err)
	}
	if got, err := os.ReadFile(fx.managedClaudeMD); err != nil || !bytes.Equal(got, editedMD) {
		t.Fatalf("CLAUDE.md mutated after drift refusal: got=%q err=%v", got, err)
	}

	// 5. Re-preview and apply with the matching 12-char --approve-plan succeeds.
	plan3 := executeWithEnv(t, fx.env, "agent-settings", "plan", "--config", fx.cfgPath, "--json")
	if plan3.err != nil {
		t.Fatalf("plan 3: err=%v", plan3.err)
	}
	var wire3 planWire
	if err := json.Unmarshal([]byte(plan3.stdout), &wire3); err != nil {
		t.Fatalf("decode plan 3: %v", err)
	}
	applied := executeWithEnv(t, fx.env, "agent-settings", "apply", "--config", fx.cfgPath, "--apply", "--approve-plan", shortDigest(wire3.Digest))
	if applied.err != nil {
		t.Fatalf("apply with matching --approve-plan: err=%v stderr=%s", applied.err, applied.stderr)
	}
	gotSettings, err := os.ReadFile(fx.defaultSettingsPath)
	if err != nil {
		t.Fatalf("read applied settings: %v", err)
	}
	if !strings.Contains(string(gotSettings), `"userEdited"`) || !strings.Contains(string(gotSettings), agentsettings.RouteClaudeMDAndAgentsMD) {
		t.Fatalf("applied settings did not preserve edit and set route: %s", gotSettings)
	}
}

func TestCLITxWriteBoundaryPreconditionAndRollback(t *testing.T) {
	t.Parallel()
	fx := newCLIAgentSettingsFixture(t)
	ctx := context.Background()

	backups := newCLIBackupStore(fx.stateDir)
	u := agentsettings.New(agentsettings.Options{
		Discovery: agentsettings.DiscoveryOptions{
			OS:        agentsettings.OSLinux,
			HomeDir:   fx.home,
			CodeRoots: []string{fx.codeRoot},
		},
		Backups: backups,
	})
	plan, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	desc, err := u.Describe(ctx)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}

	// 1. Direct write-boundary check: mutate settings.json after plan -> WriteFile
	// refuses with ErrPlanDrift BEFORE mutating the file.
	racedSettings := []byte("{\"model\":\"raced\"}\n")
	if err := os.WriteFile(fx.defaultSettingsPath, racedSettings, 0o600); err != nil {
		t.Fatalf("write raced settings: %v", err)
	}
	tx1 := newCLIUnitTx("run-race-1", desc, expectedChangesMap(plan.Changes), backups, nil)
	if err := tx1.WriteFile(ctx, fx.defaultSettingsPath, []byte(`{"model":"overwrite"}`), 0o600, contract.Owner{}); !errors.Is(err, agentsettings.ErrPlanDrift) {
		t.Fatalf("WriteFile on drifted replace target: err=%v (want ErrPlanDrift)", err)
	}
	if got, err := os.ReadFile(fx.defaultSettingsPath); err != nil || !bytes.Equal(got, racedSettings) {
		t.Fatalf("raced settings overwritten despite ErrPlanDrift: got=%q err=%v", got, err)
	}
	// Restore settings.json to original for next sub-check.
	if err := os.WriteFile(fx.defaultSettingsPath, fx.origDefaultSettings, 0o600); err != nil {
		t.Fatalf("restore orig settings: %v", err)
	}

	// 2. Direct write-boundary check: ActionCreate target appears on disk after
	// plan -> WriteFile refuses with ErrPlanDrift before overwriting it.
	racedProfile := []byte("{\"createdByOther\":true}\n")
	if err := os.WriteFile(fx.profileSettingsPath, racedProfile, 0o600); err != nil {
		t.Fatalf("write raced profile settings: %v", err)
	}
	if err := tx1.WriteFile(ctx, fx.profileSettingsPath, []byte(`{"model":"overwrite"}`), 0o600, contract.Owner{}); !errors.Is(err, agentsettings.ErrPlanDrift) {
		t.Fatalf("WriteFile on drifted create target: err=%v (want ErrPlanDrift)", err)
	}
	if got, err := os.ReadFile(fx.profileSettingsPath); err != nil || !bytes.Equal(got, racedProfile) {
		t.Fatalf("raced profile overwritten despite ErrPlanDrift: got=%q err=%v", got, err)
	}
	if err := os.Remove(fx.profileSettingsPath); err != nil {
		t.Fatalf("remove raced profile: %v", err)
	}

	// 3. Mid-apply write-boundary drift on the 3rd target (managedClaudeMD)
	// AFTER target #1 (replace) and target #2 (create) have already succeeded:
	// Apply fails with ErrPlanDrift, and rollbackPartialApply restores target #1
	// byte-for-byte and removes target #2.
	racedMD := []byte("# Concurrent write right before WriteFile\n")
	tx2 := newCLIUnitTx("run-race-2", desc, expectedChangesMap(plan.Changes), backups, nil)
	tx2.beforeWrite = func(p string) error {
		if filepath.Clean(p) == filepath.Clean(fx.managedClaudeMD) {
			return os.WriteFile(fx.managedClaudeMD, racedMD, 0o600)
		}
		return nil
	}
	applyErr := u.Apply(ctx, tx2, plan)
	if !errors.Is(applyErr, agentsettings.ErrPlanDrift) {
		t.Fatalf("mid-apply write-boundary drift: err=%v (want ErrPlanDrift)", applyErr)
	}
	// Confirm targets #1 and #2 were indeed mutated before target #3 failed.
	if len(tx2.changes) < 2 {
		t.Fatalf("expected >= 2 partial changes before drift on target #3, got %d", len(tx2.changes))
	}
	if rbErr := rollbackPartialApply(ctx, u, "run-race-2", desc, tx2, plan.Digest, nil); rbErr != nil {
		t.Fatalf("rollbackPartialApply: %v", rbErr)
	}
	if got, err := os.ReadFile(fx.defaultSettingsPath); err != nil || !bytes.Equal(got, fx.origDefaultSettings) {
		t.Fatalf("default settings after rollback: got=%q want=%q err=%v", got, fx.origDefaultSettings, err)
	}
	if _, err := os.Stat(fx.profileSettingsPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("created profile settings still exists after rollback (err=%v)", err)
	}
	if got, err := os.ReadFile(fx.managedClaudeMD); err != nil || !bytes.Equal(got, racedMD) {
		t.Fatalf("drifted CLAUDE.md overwritten instead of preserved: got=%q err=%v", got, err)
	}
}

func TestCLIPartialFailureRollback(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("read-only directory permission test requires non-root euid")
	}
	fx := newCLIAgentSettingsFixture(t)

	// Plant a sentinel previous receipt to verify a failed apply never overwrites it.
	sentinelReceipt := contract.Receipt{
		RunID:   "run-previous-good",
		Unit:    contract.UnitAgentSettings,
		Outcome: contract.OutcomeVerified,
	}
	if err := saveLastReceipt(fx.stateDir, sentinelReceipt); err != nil {
		t.Fatalf("save sentinel receipt: %v", err)
	}
	origReceiptRaw, err := os.ReadFile(receiptPathFor(fx.stateDir))
	if err != nil {
		t.Fatalf("read sentinel receipt: %v", err)
	}

	// Stage the preview first.
	prev := executeWithEnv(t, fx.env, "agent-settings", "plan", "--config", fx.cfgPath)
	if prev.err != nil {
		t.Fatalf("plan: err=%v stderr=%s", prev.err, prev.stderr)
	}

	// Make codeRoot read-only so settings.json targets (#1 replace, #2 create)
	// succeed on disk, then target #3 (codeRoot/CLAUDE.md) fails during atomic
	// temp-file creation in codeRoot.
	if err := os.Chmod(fx.codeRoot, 0o500); err != nil { //nolint:gosec // directory execute bit required for traversal
		t.Fatalf("chmod codeRoot 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(fx.codeRoot, 0o700) }) //nolint:gosec // restore owner-only directory permissions for TempDir cleanup

	applyRes := executeWithEnv(t, fx.env, "agent-settings", "apply", "--config", fx.cfgPath, "--apply")
	if applyRes.err == nil {
		t.Fatalf("expected apply to fail on read-only codeRoot, got exit 0")
	}
	if ExitCodeFor(applyRes.err) != contract.ExitFailed {
		t.Fatalf("expected clean rollback with ExitFailed (1), got exit=%d err=%v", ExitCodeFor(applyRes.err), applyRes.err)
	}

	// Target #1 must be restored byte-for-byte; target #2 must be removed;
	// target #3 must be untouched; previous receipt must be untouched.
	if got, err := os.ReadFile(fx.defaultSettingsPath); err != nil || !bytes.Equal(got, fx.origDefaultSettings) {
		t.Fatalf("default settings not rolled back:\ngot:  %q\nwant: %q (err=%v)", got, fx.origDefaultSettings, err)
	}
	if _, err := os.Stat(fx.profileSettingsPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("created profile settings.json not removed on rollback (err=%v)", err)
	}
	if got, err := os.ReadFile(fx.managedClaudeMD); err != nil || !bytes.Equal(got, fx.origManagedMD) {
		t.Fatalf("managed CLAUDE.md altered: got=%q err=%v", got, err)
	}
	if gotReceipt, err := os.ReadFile(receiptPathFor(fx.stateDir)); err != nil || !bytes.Equal(gotReceipt, origReceiptRaw) {
		t.Fatalf("failed apply modified previous receipt: got=%q want=%q err=%v", gotReceipt, origReceiptRaw, err)
	}
}

func TestCLIRepeatApplyPreservesReceiptForRevert(t *testing.T) {
	t.Parallel()
	fx := newCLIAgentSettingsFixture(t)

	// 1. First apply mutates existing files and creates profile settings.json.
	first := executeWithEnv(t, fx.env, "agent-settings", "apply", "--config", fx.cfgPath, "--apply", "--json")
	if first.err != nil {
		t.Fatalf("first apply: err=%v stderr=%s", first.err, first.stderr)
	}
	var resp1 applyResponse
	if err := json.Unmarshal([]byte(first.stdout), &resp1); err != nil {
		t.Fatalf("decode first apply: %v", err)
	}
	if resp1.Receipt == nil || len(resp1.Receipt.Changes) != 3 {
		t.Fatalf("first apply expected 3 changes in receipt, got %+v", resp1.Receipt)
	}
	receiptAfterFirst, err := os.ReadFile(receiptPathFor(fx.stateDir))
	if err != nil {
		t.Fatalf("read receipt after first apply: %v", err)
	}

	// 2. Second (repeat) apply makes 0 changes and MUST NOT overwrite last-receipt.json.
	second := executeWithEnv(t, fx.env, "agent-settings", "apply", "--config", fx.cfgPath, "--apply", "--json")
	if second.err != nil {
		t.Fatalf("second apply: err=%v stderr=%s", second.err, second.stderr)
	}
	var resp2 applyResponse
	if err := json.Unmarshal([]byte(second.stdout), &resp2); err != nil {
		t.Fatalf("decode second apply: %v", err)
	}
	if resp2.Receipt == nil || len(resp2.Receipt.Changes) != 0 {
		t.Fatalf("second apply expected 0 changes, got %+v", resp2.Receipt)
	}
	receiptAfterSecond, err := os.ReadFile(receiptPathFor(fx.stateDir))
	if err != nil {
		t.Fatalf("read receipt after second apply: %v", err)
	}
	if !bytes.Equal(receiptAfterSecond, receiptAfterFirst) {
		t.Fatalf("repeat apply overwrote previous receipt:\ngot:  %s\nwant: %s", receiptAfterSecond, receiptAfterFirst)
	}

	// 3. Revert after apply-twice MUST still restore every original file byte-for-byte
	// and remove the newly created profile settings.json.
	rev := executeWithEnv(t, fx.env, "agent-settings", "revert", "--config", fx.cfgPath, "--apply")
	if rev.err != nil {
		t.Fatalf("revert after repeat apply: err=%v stderr=%s", rev.err, rev.stderr)
	}
	if got, err := os.ReadFile(fx.defaultSettingsPath); err != nil || !bytes.Equal(got, fx.origDefaultSettings) {
		t.Fatalf("default settings after apply-twice-then-revert:\ngot:  %q\nwant: %q (err=%v)", got, fx.origDefaultSettings, err)
	}
	if got, err := os.ReadFile(fx.managedClaudeMD); err != nil || !bytes.Equal(got, fx.origManagedMD) {
		t.Fatalf("managed CLAUDE.md after apply-twice-then-revert:\ngot:  %q\nwant: %q (err=%v)", got, fx.origManagedMD, err)
	}
	if _, err := os.Stat(fx.profileSettingsPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("created profile settings.json still exists after apply-twice-then-revert (err=%v)", err)
	}
}

func assertNoWskitTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %q: %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".wskit-tmp-") {
			t.Fatalf("leftover temp file %q in %q", entry.Name(), dir)
		}
	}
}

func TestCLITxCommitBoundaryNoClobberCreateAndFinalReplaceCheck(t *testing.T) {
	t.Parallel()
	fx := newCLIAgentSettingsFixture(t)
	ctx := context.Background()

	backups := newCLIBackupStore(fx.stateDir)
	u := agentsettings.New(agentsettings.Options{
		Discovery: agentsettings.DiscoveryOptions{
			OS:        agentsettings.OSLinux,
			HomeDir:   fx.home,
			CodeRoots: []string{fx.codeRoot},
		},
		Backups: backups,
	})
	plan, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	desc, err := u.Describe(ctx)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}

	// 1. ActionCreate no-clobber commit: file appears right AFTER temp sync and
	// immediately BEFORE os.Link -> fails with ErrPlanDrift and preserves the
	// concurrently created file without leaving temp files behind.
	concurrentCreate := []byte("{\"concurrentCreate\":true}\n")
	txCreate := newCLIUnitTx("run-noclobber", desc, expectedChangesMap(plan.Changes), backups, nil)
	txCreate.beforeCommit = func(p string) error {
		if filepath.Clean(p) == filepath.Clean(fx.profileSettingsPath) {
			return os.WriteFile(fx.profileSettingsPath, concurrentCreate, 0o600)
		}
		return nil
	}
	if err := txCreate.WriteFile(ctx, fx.profileSettingsPath, []byte(`{"overwritten":true}`), 0o600, contract.Owner{}); !errors.Is(err, agentsettings.ErrPlanDrift) {
		t.Fatalf("no-clobber create commit: err=%v (want ErrPlanDrift)", err)
	}
	if got, err := os.ReadFile(fx.profileSettingsPath); err != nil || !bytes.Equal(got, concurrentCreate) {
		t.Fatalf("concurrently created file clobbered: got=%q want=%q err=%v", got, concurrentCreate, err)
	}
	assertNoWskitTempFiles(t, filepath.Dir(fx.profileSettingsPath))

	// 2. ActionReplace final check: target is edited right AFTER backup and temp
	// sync and immediately BEFORE os.Rename -> fails with ErrPlanDrift and
	// preserves the concurrent edit without leaving temp files behind.
	concurrentEdit := []byte("{\"editedDuringBackup\":true}\n")
	txReplace := newCLIUnitTx("run-finalcheck", desc, expectedChangesMap(plan.Changes), backups, nil)
	txReplace.beforeCommit = func(p string) error {
		if filepath.Clean(p) == filepath.Clean(fx.defaultSettingsPath) {
			return os.WriteFile(fx.defaultSettingsPath, concurrentEdit, 0o600)
		}
		return nil
	}
	if err := txReplace.WriteFile(ctx, fx.defaultSettingsPath, []byte(`{"overwritten":true}`), 0o600, contract.Owner{}); !errors.Is(err, agentsettings.ErrPlanDrift) {
		t.Fatalf("final replace commit check: err=%v (want ErrPlanDrift)", err)
	}
	if got, err := os.ReadFile(fx.defaultSettingsPath); err != nil || !bytes.Equal(got, concurrentEdit) {
		t.Fatalf("concurrent edit overwritten during replace: got=%q want=%q err=%v", got, concurrentEdit, err)
	}
	assertNoWskitTempFiles(t, filepath.Dir(fx.defaultSettingsPath))

	// 3. ActionReplace final check rejects a symlink swap immediately before rename.
	decoyPath := filepath.Join(fx.codeRoot, "decoy.md")
	decoyContent := []byte("# Decoy target\n")
	if err := os.WriteFile(decoyPath, decoyContent, 0o600); err != nil {
		t.Fatalf("write decoy: %v", err)
	}
	txSymlink := newCLIUnitTx("run-symlinkcheck", desc, expectedChangesMap(plan.Changes), backups, nil)
	txSymlink.beforeCommit = func(p string) error {
		if filepath.Clean(p) == filepath.Clean(fx.managedClaudeMD) {
			if err := os.Remove(fx.managedClaudeMD); err != nil {
				return err
			}
			return os.Symlink(decoyPath, fx.managedClaudeMD)
		}
		return nil
	}
	if err := txSymlink.WriteFile(ctx, fx.managedClaudeMD, []byte("# Overwritten\n"), 0o600, contract.Owner{}); !errors.Is(err, agentsettings.ErrSymlinkTarget) {
		t.Fatalf("final replace symlink check: err=%v (want ErrSymlinkTarget)", err)
	}
	if got, err := os.ReadFile(decoyPath); err != nil || !bytes.Equal(got, decoyContent) { //nolint:gosec // test temp dir
		t.Fatalf("decoy modified through symlink: got=%q err=%v", got, err)
	}
	assertNoWskitTempFiles(t, filepath.Dir(fx.managedClaudeMD))
}

func TestCLIReceiptSaveFailureRollback(t *testing.T) {
	t.Parallel()

	t.Run("preserves_prior_receipt_on_read_only_state_dir", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("read-only state directory permission test requires non-root euid")
		}
		fx := newCLIAgentSettingsFixture(t)

		// Plant a sentinel prior receipt and ensure backups dir exists and stays
		// writable so Apply + Verify succeed and only saveLastReceipt fails.
		sentinelReceipt := contract.Receipt{
			RunID:   "run-prior-verified",
			Unit:    contract.UnitAgentSettings,
			Outcome: contract.OutcomeVerified,
		}
		if err := saveLastReceipt(fx.stateDir, sentinelReceipt); err != nil {
			t.Fatalf("save sentinel receipt: %v", err)
		}
		origReceiptRaw, err := os.ReadFile(receiptPathFor(fx.stateDir))
		if err != nil {
			t.Fatalf("read sentinel receipt: %v", err)
		}
		backupsRoot := filepath.Join(fx.stateDir, agentSettingsStateSubdir, agentSettingsBackupsDir)
		if err := os.MkdirAll(backupsRoot, 0o700); err != nil {
			t.Fatalf("mkdir backups root: %v", err)
		}

		// Stage preview before locking the agent-settings state directory.
		prev := executeWithEnv(t, fx.env, "agent-settings", "plan", "--config", fx.cfgPath)
		if prev.err != nil {
			t.Fatalf("plan: err=%v stderr=%s", prev.err, prev.stderr)
		}

		agentStateDir := filepath.Join(fx.stateDir, agentSettingsStateSubdir)
		if err := os.Chmod(agentStateDir, 0o500); err != nil { //nolint:gosec // directory execute bit required for traversal
			t.Fatalf("chmod agent-settings state dir 0500: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(agentStateDir, 0o700) }) //nolint:gosec // restore owner-only directory permissions for TempDir cleanup

		applyRes := executeWithEnv(t, fx.env, "agent-settings", "apply", "--config", fx.cfgPath, "--apply")
		if applyRes.err == nil {
			t.Fatalf("expected apply to fail when last-receipt.json cannot be saved")
		}
		if ExitCodeFor(applyRes.err) != contract.ExitFailed {
			t.Fatalf("expected clean rollback with ExitFailed (1), got exit=%d err=%v", ExitCodeFor(applyRes.err), applyRes.err)
		}

		// Every mutated target must be rolled back byte-for-byte, the created
		// profile settings.json removed, and the prior receipt preserved.
		if got, err := os.ReadFile(fx.defaultSettingsPath); err != nil || !bytes.Equal(got, fx.origDefaultSettings) {
			t.Fatalf("default settings not rolled back after receipt-save failure:\ngot:  %q\nwant: %q (err=%v)", got, fx.origDefaultSettings, err)
		}
		if got, err := os.ReadFile(fx.managedClaudeMD); err != nil || !bytes.Equal(got, fx.origManagedMD) {
			t.Fatalf("managed CLAUDE.md not rolled back after receipt-save failure:\ngot:  %q\nwant: %q (err=%v)", got, fx.origManagedMD, err)
		}
		if _, err := os.Stat(fx.profileSettingsPath); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("created profile settings.json not removed after receipt-save failure (err=%v)", err)
		}
		if gotReceipt, err := os.ReadFile(receiptPathFor(fx.stateDir)); err != nil || !bytes.Equal(gotReceipt, origReceiptRaw) {
			t.Fatalf("prior receipt modified after receipt-save failure: got=%q want=%q err=%v", gotReceipt, origReceiptRaw, err)
		}
	})

	t.Run("rolls_back_when_receipt_path_is_directory", func(t *testing.T) {
		t.Parallel()
		fx := newCLIAgentSettingsFixture(t)

		// Put a non-empty directory at last-receipt.json so os.Rename fails
		// unconditionally (including under root euid).
		receiptDir := receiptPathFor(fx.stateDir)
		if err := os.MkdirAll(receiptDir, 0o700); err != nil {
			t.Fatalf("mkdir receipt dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(receiptDir, "blocker"), []byte("block"), 0o600); err != nil {
			t.Fatalf("write blocker: %v", err)
		}

		applyRes := executeWithEnv(t, fx.env, "agent-settings", "apply", "--config", fx.cfgPath, "--apply")
		if applyRes.err == nil {
			t.Fatalf("expected apply to fail when last-receipt.json is a directory")
		}
		if ExitCodeFor(applyRes.err) != contract.ExitFailed {
			t.Fatalf("expected clean rollback with ExitFailed (1), got exit=%d err=%v", ExitCodeFor(applyRes.err), applyRes.err)
		}
		if got, err := os.ReadFile(fx.defaultSettingsPath); err != nil || !bytes.Equal(got, fx.origDefaultSettings) {
			t.Fatalf("default settings not rolled back: got=%q want=%q err=%v", got, fx.origDefaultSettings, err)
		}
		if got, err := os.ReadFile(fx.managedClaudeMD); err != nil || !bytes.Equal(got, fx.origManagedMD) {
			t.Fatalf("managed CLAUDE.md not rolled back: got=%q want=%q err=%v", got, fx.origManagedMD, err)
		}
		if _, err := os.Stat(fx.profileSettingsPath); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("created profile settings.json not removed after rollback (err=%v)", err)
		}
	})
}

func TestCLIReceiptSaveFailurePreservesInterveningEdit(t *testing.T) {
	t.Parallel()

	t.Run("preserves_edited_replace_and_create_targets", func(t *testing.T) {
		t.Parallel()
		fx := newCLIAgentSettingsFixture(t)
		ctx := context.Background()

		// Plant a prior verified receipt to confirm it stays intact on failure.
		sentinelReceipt := contract.Receipt{
			RunID:   "run-prior-verified",
			Unit:    contract.UnitAgentSettings,
			Outcome: contract.OutcomeVerified,
		}
		if err := saveLastReceipt(fx.stateDir, sentinelReceipt); err != nil {
			t.Fatalf("save sentinel receipt: %v", err)
		}
		origReceiptRaw, err := os.ReadFile(receiptPathFor(fx.stateDir))
		if err != nil {
			t.Fatalf("read sentinel receipt: %v", err)
		}

		backups := newCLIBackupStore(fx.stateDir)
		u := agentsettings.New(agentsettings.Options{
			Discovery: agentsettings.DiscoveryOptions{
				OS:        agentsettings.OSLinux,
				HomeDir:   fx.home,
				CodeRoots: []string{fx.codeRoot},
			},
			Backups: backups,
		})
		plan, err := u.Plan(ctx, contract.Inputs{})
		if err != nil {
			t.Fatalf("plan: %v", err)
		}
		desc, err := u.Describe(ctx)
		if err != nil {
			t.Fatalf("describe: %v", err)
		}

		// Simulate another process editing both an ActionReplace target and an
		// ActionCreate target after Verify succeeded, right as receipt save fails.
		interveningDefault := []byte("{\"model\":\"intervening-user-edit\"}\n")
		interveningProfile := []byte("{\"model\":\"intervening-profile-edit\"}\n")
		saveReceiptFail := func(_ string, r contract.Receipt) error {
			if len(r.Changes) != 3 {
				t.Errorf("expected 3 applied changes before receipt save, got %d", len(r.Changes))
			}
			if err := os.WriteFile(fx.defaultSettingsPath, interveningDefault, 0o600); err != nil {
				return err
			}
			if err := os.WriteFile(fx.profileSettingsPath, interveningProfile, 0o600); err != nil {
				return err
			}
			return errors.New("simulated last-receipt.json write failure")
		}

		_, _, applyErr := applyAndCommitAgentSettings(
			ctx, u, "run-intervening-edit", desc, plan, backups, nil, fx.stateDir, saveReceiptFail,
		)
		if applyErr == nil {
			t.Fatalf("expected recovery error when rollback encounters intervening edits")
		}
		if ExitCodeFor(applyErr) != contract.ExitRecoveryBlocks {
			t.Fatalf("expected ExitRecoveryBlocks (4), got exit=%d err=%v", ExitCodeFor(applyErr), applyErr)
		}
		if !errors.Is(applyErr, agentsettings.ErrPlanDrift) {
			t.Fatalf("expected ErrPlanDrift in recovery error, got: %v", applyErr)
		}

		// Intervening edits MUST be preserved untouched (neither overwritten nor deleted).
		if got, err := os.ReadFile(fx.defaultSettingsPath); err != nil || !bytes.Equal(got, interveningDefault) {
			t.Fatalf("intervening edit on ActionReplace target was clobbered:\ngot:  %q\nwant: %q (err=%v)", got, interveningDefault, err)
		}
		if got, err := os.ReadFile(fx.profileSettingsPath); err != nil || !bytes.Equal(got, interveningProfile) {
			t.Fatalf("intervening edit on ActionCreate target was deleted or clobbered:\ngot:  %q\nwant: %q (err=%v)", got, interveningProfile, err)
		}
		// Un-edited target MUST still be cleanly rolled back byte-for-byte.
		if got, err := os.ReadFile(fx.managedClaudeMD); err != nil || !bytes.Equal(got, fx.origManagedMD) {
			t.Fatalf("un-edited managed CLAUDE.md was not rolled back:\ngot:  %q\nwant: %q (err=%v)", got, fx.origManagedMD, err)
		}
		// Prior receipt MUST remain intact.
		if gotReceipt, err := os.ReadFile(receiptPathFor(fx.stateDir)); err != nil || !bytes.Equal(gotReceipt, origReceiptRaw) {
			t.Fatalf("prior receipt modified: got=%q want=%q err=%v", gotReceipt, origReceiptRaw, err)
		}
	})

	t.Run("preserves_symlink_swap_before_receipt_rollback", func(t *testing.T) {
		t.Parallel()
		fx := newCLIAgentSettingsFixture(t)
		ctx := context.Background()

		backups := newCLIBackupStore(fx.stateDir)
		u := agentsettings.New(agentsettings.Options{
			Discovery: agentsettings.DiscoveryOptions{
				OS:        agentsettings.OSLinux,
				HomeDir:   fx.home,
				CodeRoots: []string{fx.codeRoot},
			},
			Backups: backups,
		})
		plan, err := u.Plan(ctx, contract.Inputs{})
		if err != nil {
			t.Fatalf("plan: %v", err)
		}
		desc, err := u.Describe(ctx)
		if err != nil {
			t.Fatalf("describe: %v", err)
		}

		decoyPath := filepath.Join(fx.codeRoot, "symlink-decoy.json")
		decoyBody := []byte("{\"decoy\":true}\n")
		if err := os.WriteFile(decoyPath, decoyBody, 0o600); err != nil {
			t.Fatalf("write decoy: %v", err)
		}

		saveReceiptFail := func(_ string, _ contract.Receipt) error {
			if err := os.Remove(fx.profileSettingsPath); err != nil {
				return err
			}
			if err := os.Symlink(decoyPath, fx.profileSettingsPath); err != nil {
				return err
			}
			return errors.New("simulated receipt failure after symlink swap")
		}

		_, _, applyErr := applyAndCommitAgentSettings(
			ctx, u, "run-intervening-symlink", desc, plan, backups, nil, fx.stateDir, saveReceiptFail,
		)
		if ExitCodeFor(applyErr) != contract.ExitRecoveryBlocks {
			t.Fatalf("expected ExitRecoveryBlocks (4), got exit=%d err=%v", ExitCodeFor(applyErr), applyErr)
		}
		if !errors.Is(applyErr, agentsettings.ErrSymlinkTarget) {
			t.Fatalf("expected ErrSymlinkTarget in recovery error, got: %v", applyErr)
		}
		if info, err := os.Lstat(fx.profileSettingsPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink at profileSettingsPath was removed or overwritten (err=%v)", err)
		}
		if got, err := os.ReadFile(decoyPath); err != nil || !bytes.Equal(got, decoyBody) { //nolint:gosec // test temp dir
			t.Fatalf("decoy modified through symlink: got=%q err=%v", got, err)
		}
		// Un-drifted targets were still rolled back cleanly.
		if got, err := os.ReadFile(fx.defaultSettingsPath); err != nil || !bytes.Equal(got, fx.origDefaultSettings) {
			t.Fatalf("default settings not rolled back: got=%q want=%q err=%v", got, fx.origDefaultSettings, err)
		}
		if got, err := os.ReadFile(fx.managedClaudeMD); err != nil || !bytes.Equal(got, fx.origManagedMD) {
			t.Fatalf("managed CLAUDE.md not rolled back: got=%q want=%q err=%v", got, fx.origManagedMD, err)
		}
	})
}
