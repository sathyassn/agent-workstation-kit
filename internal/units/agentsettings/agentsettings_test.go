package agentsettings_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type fakeHost struct {
	*agentsettings.OSHost
	username string
	uid      int
	gid      int
}

func (f *fakeHost) CurrentUser(context.Context) (string, contract.Owner, error) {
	return f.username, contract.Owner{UID: f.uid, GID: f.gid}, nil
}

type backupMetaEntry struct {
	mode  fs.FileMode
	owner contract.Owner
}

// revertTx is a unit-local revert harness exercising Unit.Revert directly until
// EPC-005 wires full engine-driven revert transactions.
type revertTx struct {
	declared   map[string]bool
	backups    map[contract.BackupRef][]byte
	backupMeta map[contract.BackupRef]backupMetaEntry
	failPath   string
	failedOnce map[string]bool
	events     []contract.Event
}

var (
	_ contract.Tx                    = (*revertTx)(nil)
	_ agentsettings.BackupReader     = (*revertTx)(nil)
	_ agentsettings.BackupMetaReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) BackupMeta(ref contract.BackupRef) (fs.FileMode, contract.Owner, bool) {
	m, ok := r.backupMeta[ref]
	return m.mode, m.owner, ok
}

func (r *revertTx) shouldFail(path string) bool {
	if r.failPath == "" || r.failPath != path {
		return false
	}
	if r.failedOnce == nil {
		r.failedOnce = map[string]bool{}
	}
	if r.failedOnce[path] {
		return false
	}
	r.failedOnce[path] = true
	return true
}

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert write interruption")
	}
	tmp := path + ".revert-tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(tmp, perm); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return os.Rename(tmp, path)
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert remove interruption")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

func (r *revertTx) Emit(e contract.Event) { r.events = append(r.events, e) }
func (r *revertTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return errors.New("not implemented")
}
func (r *revertTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error {
	return errors.New("not implemented")
}
func (r *revertTx) RemoveBlock(context.Context, string, contract.BlockID) error {
	return errors.New("not implemented")
}
func (r *revertTx) Package(context.Context, contract.PackageState) error {
	return errors.New("not implemented")
}
func (r *revertTx) Service(context.Context, contract.ServiceState) error {
	return errors.New("not implemented")
}
func (r *revertTx) UserGroup(context.Context, contract.UserGroupState) error {
	return errors.New("not implemented")
}
func (r *revertTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{}, errors.New("not implemented")
}
func (r *revertTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return errors.New("not implemented")
}
func (r *revertTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("not implemented")
}

func TestConfigTrustTrustSyncPlaceholdersAndProjectOverrideDetection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Fail closed on unknown keys and invalid mode values.
	for _, tc := range []struct {
		name string
		in   map[contract.ConfigKey]string
	}{
		{"unknown_key", map[contract.ConfigKey]string{contract.ConfigKey("agent_settings.extra"): "1"}},
		{"bad_claude_mode", map[contract.ConfigKey]string{agentsettings.ConfigKeyClaudeMode: "yolo"}},
		{"bad_codex_approval", map[contract.ConfigKey]string{agentsettings.ConfigKeyCodexApproval: "always"}},
		{"bad_grok_mode", map[contract.ConfigKey]string{agentsettings.ConfigKeyGrokMode: "unsafe"}},
		{"bad_agy_mode", map[contract.ConfigKey]string{agentsettings.ConfigKeyAgyMode: "manual"}},
	} {
		tc.in[agentsettings.ConfigKeyLogin] = "agents-only"
		if _, _, err := agentsettings.ParseConfig(tc.in); !errors.Is(err, agentsettings.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(%s) = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	// AC-2: SandboxException requires command, reason, and undo.
	if err := agentsettings.ValidateSandboxException(agentsettings.SandboxException{Command: "git status"}); !errors.Is(err, agentsettings.ErrInvalidConfig) {
		t.Fatalf("ValidateSandboxException(incomplete) = %v, want ErrInvalidConfig", err)
	}
	if err := agentsettings.ValidateSandboxException(agentsettings.SandboxException{
		Command: agentsettings.AgyOrcaAllowRule,
		Reason:  "Allow worker orchestration reporting without prompting",
		Undo:    "Remove the entry from permissions.allow in ~/.gemini/antigravity-cli/settings.json",
	}); err != nil {
		t.Fatalf("ValidateSandboxException(valid): %v", err)
	}

	// High 1: Codex config with pre-existing top-level approval_policy + [table] MUST replace/deduplicate
	// top-level keys BEFORE the first [table], and Grok config with [ui] # comment MUST update in place!
	defCfg, _, err := agentsettings.ParseConfig(agentsOnly().Config)
	if err != nil {
		t.Fatalf("ParseConfig(agents-only): %v", err)
	}
	codexRendered := string(agentsettings.RenderCodexConfig([]byte("approval_policy = \"on-request\"\nmodel = \"example-model\"\n\n[projects.\"/work/acme\"]\ntrust_level = \"trusted\"\n"), defCfg))
	idxApproval := strings.Index(codexRendered, "approval_policy = \"never\"")
	idxTable := strings.Index(codexRendered, "[projects.\"/work/acme\"]")
	if idxApproval < 0 || idxTable < 0 || idxApproval > idxTable || strings.Count(codexRendered, "approval_policy") != 1 || !strings.Contains(codexRendered, "model = \"example-model\"") {
		t.Fatalf("RenderCodexConfig duplicated or misplaced top-level key:\n%s", codexRendered)
	}
	grokRendered := string(agentsettings.RenderGrokConfig([]byte("[ui] # user ui settings\ntheme = \"dark\"\npermission_mode = \"manual\"\n"), defCfg))
	if strings.Count(grokRendered, "[ui]") != 1 || !strings.Contains(grokRendered, "permission_mode = \"auto\"") || !strings.Contains(grokRendered, "theme = \"dark\"") {
		t.Fatalf("RenderGrokConfig failed in-place [ui] # comment update:\n%s", grokRendered)
	}

	// AC-6: Codex folder trust sync only trusts owner-allowlisted repos (excludes third-party clones
	// and never reports an explicitly untrusted repo as trusted).
	updated, trusted := agentsettings.SyncCodexTrust([]byte("approval_policy = \"never\"\n\n[projects.\"/work/acme-untrusted\"]\ntrust_level = \"untrusted\"\n"), []agentsettings.RepoCandidate{
		{Path: "/work/acme-repo", Owner: "acme"},
		{Path: "/work/acme-untrusted", Owner: "acme"},
		{Path: "/work/third-party", Owner: "other-org"},
	}, []string{"acme"})
	if len(trusted) != 1 || trusted[0] != "/work/acme-repo" {
		t.Fatalf("SyncCodexTrust trusted = %v, want [/work/acme-repo]", trusted)
	}
	if !strings.Contains(string(updated), "[projects.\"/work/acme-repo\"]") || strings.Contains(string(updated), "third-party") {
		t.Fatalf("SyncCodexTrust output unexpected:\n%s", updated)
	}

	// AC-8: Claude Linux sandbox placeholders: only exact 0-byte read-only names are candidates;
	// unrelated empty files and non-empty files with those names are untouched; refuses when sandbox active.
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	claudeDir := filepath.Join(realTmp, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatalf("mkdir claudeDir: %v", err)
	}
	placeholder := filepath.Join(claudeDir, "hooks")
	if err := os.WriteFile(placeholder, nil, 0o400); err != nil {
		t.Fatalf("write placeholder: %v", err)
	}
	nonEmpty := filepath.Join(claudeDir, "skills")
	if err := os.WriteFile(nonEmpty, []byte("real content"), 0o400); err != nil {
		t.Fatalf("write nonEmpty: %v", err)
	}
	unrelatedEmpty := filepath.Join(claudeDir, "notes.txt")
	if err := os.WriteFile(unrelatedEmpty, nil, 0o400); err != nil {
		t.Fatalf("write unrelatedEmpty: %v", err)
	}
	cands, err := agentsettings.ScanClaudePlaceholders(claudeDir)
	if err != nil || len(cands) != 1 || cands[0] != placeholder {
		t.Fatalf("ScanClaudePlaceholders = (%v, %v), want [%s]", cands, err, placeholder)
	}
	if _, err := agentsettings.RemoveClaudePlaceholders(claudeDir, 1); !errors.Is(err, agentsettings.ErrSandboxActive) {
		t.Fatalf("RemoveClaudePlaceholders(active) = %v, want ErrSandboxActive", err)
	}
	removed, err := agentsettings.RemoveClaudePlaceholders(claudeDir, 0)
	if err != nil || len(removed) != 1 || removed[0] != placeholder {
		t.Fatalf("RemoveClaudePlaceholders(idle) = (%v, %v), want [%s]", removed, err, placeholder)
	}
	if _, err := os.Stat(nonEmpty); err != nil {
		t.Fatalf("nonEmpty file was unexpectedly removed: %v", err)
	}
	if _, err := os.Stat(unrelatedEmpty); err != nil {
		t.Fatalf("unrelatedEmpty file was unexpectedly removed: %v", err)
	}

	// AC-5: detect project-level .claude/settings.json defaultMode overrides.
	repoDir := filepath.Join(realTmp, "repo-with-override")
	if err := os.MkdirAll(filepath.Join(repoDir, ".claude"), 0o700); err != nil {
		t.Fatalf("mkdir repo .claude: %v", err)
	}
	overrideFile := filepath.Join(repoDir, ".claude", "settings.json")
	if err := os.WriteFile(overrideFile, []byte(`{"permissions":{"defaultMode":"plan"}}`), 0o600); err != nil {
		t.Fatalf("write overrideFile: %v", err)
	}
	overrides, err := agentsettings.DetectProjectModeOverrides([]string{repoDir})
	if err != nil || len(overrides) != 1 || overrides[0] != overrideFile {
		t.Fatalf("DetectProjectModeOverrides = (%v, %v), want [%s]", overrides, err, overrideFile)
	}

	// Running as root MUST fail closed with ErrWrongAccount.
	osHost, err := agentsettings.NewOSHost(agentsettings.WithOS("linux"), agentsettings.WithHomes(agentsettings.Homes{
		Claude: []string{claudeDir},
	}))
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	rootHost := &fakeHost{OSHost: osHost, username: "root", uid: 0, gid: 0}
	if _, err := agentsettings.New(rootHost).Plan(ctx, contract.Inputs{}); !errors.Is(err, agentsettings.ErrWrongAccount) {
		t.Fatalf("Plan(root) = %v, want ErrWrongAccount", err)
	}
}

func TestMultiHomeApplyAgyEffectiveModeVerifyMissingDirBlockerAndInterruptedRevert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	claude1 := filepath.Join(realTmp, "profile-a")
	claude2 := filepath.Join(realTmp, "profile-b")
	codex1 := filepath.Join(realTmp, "profile-c")
	grok1 := filepath.Join(realTmp, "profile-d")
	agy1 := filepath.Join(realTmp, "agy-1")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	if err := os.MkdirAll(journalDir, 0o700); err != nil {
		t.Fatalf("mkdir journalDir: %v", err)
	}

	osHost, err := agentsettings.NewOSHost(
		agentsettings.WithOS("linux"),
		agentsettings.WithHomes(agentsettings.Homes{
			Claude: []string{claude1, claude2},
			Codex:  []string{codex1},
			Grok:   []string{grok1},
			Agy:    []string{agy1},
		}),
	)
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	fh := &fakeHost{OSHost: osHost, username: "agent-01", uid: os.Getuid(), gid: os.Getgid()}
	u := agentsettings.New(fh)

	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc009")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc009"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	// 0. Missing parent dirs: Plan MUST report explicit blockers (matching engine backupOne).
	blockedPlan, err := eng.Plan(ctx, u, agentsOnly())
	if err != nil {
		t.Fatalf("eng.Plan(missing dirs): %v", err)
	}
	if len(blockedPlan.BlockedBy) != 5 {
		t.Fatalf("Plan(missing dirs).BlockedBy len=%d (%v), want 5", len(blockedPlan.BlockedBy), blockedPlan.BlockedBy)
	}

	for _, d := range []string{claude1, claude2, codex1, grok1, agy1} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Pre-populate claude1/settings.json with user keys + mode 0640 to prove:
	// (a) Apply merges into existing JSON while keeping user keys,
	// (b) Revert restores the user file byte-for-byte with mode 0640, and
	// (c) Corrupted backup bytes fail closed with ErrChecksumMismatch before any mutation!
	claude1File := filepath.Join(claude1, "settings.json")
	origClaude1 := []byte("{\n  \"theme\": \"dark\",\n  \"customKey\": 42\n}\n")
	if err := os.WriteFile(claude1File, origClaude1, 0o600); err != nil {
		t.Fatalf("write origClaude1: %v", err)
	}
	if err := os.Chmod(claude1File, 0o640); err != nil { //nolint:gosec // test metadata restore
		t.Fatalf("chmod claude1File: %v", err)
	}

	// 1. Multi-home Plan + Apply via real engine.
	plan, err := eng.Plan(ctx, u, agentsOnly())
	if err != nil || len(plan.BlockedBy) != 0 {
		t.Fatalf("eng.Plan(ready) = (%+v, %v), want 0 blockers", plan, err)
	}
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("eng.Apply: %v", err)
	}

	// Verify AC-13 Claude instructions route + bypassPermissions in BOTH Claude homes,
	// and verify claude1 preserved existing user keys!
	for _, cdir := range []string{claude1, claude2} {
		raw, err := os.ReadFile(filepath.Join(cdir, "settings.json")) //nolint:gosec // temp settings
		if err != nil {
			t.Fatalf("read %s/settings.json: %v", cdir, err)
		}
		if !strings.Contains(string(raw), agentsettings.ClaudeInstructionFilesValue) || !strings.Contains(string(raw), "bypassPermissions") {
			t.Fatalf("%s/settings.json missing expected AC-3/AC-13 settings:\n%s", cdir, raw)
		}
	}
	rawC1, _ := os.ReadFile(claude1File) //nolint:gosec // temp settings
	if !strings.Contains(string(rawC1), `"theme": "dark"`) || !strings.Contains(string(rawC1), `"customKey": 42`) {
		t.Fatalf("claude1/settings.json dropped existing user keys:\n%s", rawC1)
	}

	// Verify AC-10: simulate agy rewriting settings.json (dropping agentMode and adding runtime key)
	// while keeping the AC-9 Orca allow rule; effective mode is still "auto", so Verify MUST still pass!
	// DO NOT write original bytes back: Revert MUST handle rewritten agy without blocking other homes!
	agyFile := filepath.Join(agy1, "settings.json")
	rewritten := fmt.Sprintf("{\n  \"lastOpened\": 123,\n  \"permissions\": {\n    \"allow\": [\n      %q\n    ]\n  }\n}\n", agentsettings.AgyOrcaAllowRule)
	if err := os.WriteFile(agyFile, []byte(rewritten), 0o600); err != nil {
		t.Fatalf("rewrite agyFile: %v", err)
	}
	verRes, err := u.Verify(ctx, plan)
	if err != nil || verRes.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify(after agy dropped agentMode, effective=auto) = (%+v, %v), want OutcomeVerified", verRes, err)
	}

	// 2. Load verified receipt and test:
	// (a) Backup checksum mismatch fails closed BEFORE mutating any file;
	// (b) Interrupted Revert resumes cleanly, restores claude1 byte-for-byte with mode 0640,
	//     strips only kit keys from rewritten agyFile while keeping lastOpened=123, and removes created files!
	entries, _ := os.ReadDir(filepath.Join(journalDir, "receipts"))
	var receipt contract.Receipt
	for _, en := range entries {
		raw, _ := os.ReadFile(filepath.Join(journalDir, "receipts", en.Name())) //nolint:gosec // temp receipt
		var cand contract.Receipt
		if err := json.Unmarshal(raw, &cand); err == nil && cand.Outcome == contract.OutcomeVerified {
			receipt = cand
		}
	}
	if receipt.RunID == "" {
		t.Fatalf("did not find verified receipt")
	}
	var c1BackupRef contract.BackupRef
	for _, ch := range receipt.Changes {
		if ch.Target == claude1File && ch.Action == contract.ActionReplace {
			c1BackupRef = ch.Backup
		}
	}
	if c1BackupRef == "" {
		t.Fatalf("did not find replace backup ref for %s in receipt %+v", claude1File, receipt.Changes)
	}

	declared := map[string]bool{
		claude1File:                             true,
		filepath.Join(claude2, "settings.json"): true,
		filepath.Join(codex1, "config.toml"):    true,
		filepath.Join(grok1, "config.toml"):     true,
		agyFile:                                 true,
	}

	// (a) Corrupted backup MUST fail closed with ErrChecksumMismatch.
	badTx := &revertTx{
		declared: declared,
		backups:  map[contract.BackupRef][]byte{c1BackupRef: []byte("corrupted")},
	}
	if err := agentsettings.New(fh).Revert(ctx, badTx, receipt); !errors.Is(err, agentsettings.ErrChecksumMismatch) {
		t.Fatalf("Revert(corrupted backup) = %v, want ErrChecksumMismatch", err)
	}

	// (b) Interrupted Revert with valid backup + 0640 metadata, with rewritten agyFile still on disk!
	rtx := &revertTx{
		declared: declared,
		backups:  map[contract.BackupRef][]byte{c1BackupRef: origClaude1},
		backupMeta: map[contract.BackupRef]backupMetaEntry{
			c1BackupRef: {mode: 0o640, owner: contract.Owner{UID: os.Getuid(), GID: os.Getgid()}},
		},
		failPath: filepath.Join(codex1, "config.toml"),
	}
	if err := agentsettings.New(fh).Revert(ctx, rtx, receipt); err == nil {
		t.Fatalf("expected injected revert interruption")
	}
	rtx.failPath = ""
	if err := agentsettings.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("resumed Revert: %v", err)
	}

	// claude1 MUST be restored byte-for-byte with mode 0640.
	restoredC1, err := os.ReadFile(claude1File) //nolint:gosec // temp settings
	if err != nil || !bytes.Equal(restoredC1, origClaude1) {
		t.Fatalf("claude1 after Revert = (%q, %v), want %q", restoredC1, err, origClaude1)
	}
	c1Info, err := os.Stat(claude1File)
	if err != nil || c1Info.Mode().Perm() != 0o640 {
		t.Fatalf("claude1 mode after Revert = (%v, %v), want 0640", c1Info, err)
	}

	// agyFile MUST have kit-owned rule stripped while keeping agy's lastOpened key!
	rawAgy, err := os.ReadFile(agyFile) //nolint:gosec // temp settings
	if err != nil {
		t.Fatalf("read agyFile after Revert: %v", err)
	}
	if strings.Contains(string(rawAgy), agentsettings.AgyOrcaAllowRule) || !strings.Contains(string(rawAgy), `"lastOpened": 123`) {
		t.Fatalf("agyFile after Revert unexpected:\n%s", rawAgy)
	}

	// Created files in claude2, codex1, grok1 MUST be removed.
	for _, p := range []string{
		filepath.Join(claude2, "settings.json"),
		filepath.Join(codex1, "config.toml"),
		filepath.Join(grok1, "config.toml"),
	} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s removed on Revert, got err=%v", p, err)
		}
	}
	if err := agentsettings.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}

	// 3. Replace-revert for rewritten agy settings.json: pre-existing agentMode="plan",
	// custom allow rule, and mode 0640 MUST be restored even after agy rewrites settings.json!
	agyReplaceDir := filepath.Join(realTmp, "agy-replace")
	if err := os.MkdirAll(agyReplaceDir, 0o700); err != nil {
		t.Fatalf("mkdir agyReplaceDir: %v", err)
	}
	agyReplaceFile := filepath.Join(agyReplaceDir, "settings.json")
	origAgy := []byte("{\n  \"agentMode\": \"plan\",\n  \"permissions\": {\n    \"allow\": [\n      \"custom-rule\"\n    ]\n  }\n}\n")
	if err := os.WriteFile(agyReplaceFile, origAgy, 0o600); err != nil {
		t.Fatalf("write origAgy: %v", err)
	}
	if err := os.Chmod(agyReplaceFile, 0o640); err != nil { //nolint:gosec // test metadata restore
		t.Fatalf("chmod origAgy: %v", err)
	}
	agyHostOS, err := agentsettings.NewOSHost(agentsettings.WithOS("linux"), agentsettings.WithHomes(agentsettings.Homes{Agy: []string{agyReplaceDir}}))
	if err != nil {
		t.Fatalf("NewOSHost(agyReplace): %v", err)
	}
	agyFH := &fakeHost{OSHost: agyHostOS, username: "agent-01", uid: os.Getuid(), gid: os.Getgid()}
	agyUnit := agentsettings.New(agyFH)
	agyEng, err := engine.New(engine.Options{
		JournalDir:      filepath.Join(realTmp, "journal-agy-replace"),
		HostLock:        filepath.Join(realTmp, "host-agy-replace.lock"),
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc009-agy")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc009-agy"}},
	})
	if err != nil {
		t.Fatalf("engine.New(agyReplace): %v", err)
	}
	if err := os.MkdirAll(filepath.Join(realTmp, "journal-agy-replace"), 0o700); err != nil {
		t.Fatalf("mkdir journal-agy-replace: %v", err)
	}
	agyPlan, err := agyEng.Plan(ctx, agyUnit, agentsOnly())
	if err != nil {
		t.Fatalf("agyEng.Plan: %v", err)
	}
	if err := agyEng.Apply(ctx, agyUnit, agyPlan); err != nil {
		t.Fatalf("agyEng.Apply: %v", err)
	}
	// Simulate agy rewriting settings.json (dropping agentMode and adding lastOpened: 99).
	agyRewritten := fmt.Sprintf("{\n  \"lastOpened\": 99,\n  \"permissions\": {\n    \"allow\": [\n      \"custom-rule\",\n      %q\n    ]\n  }\n}\n", agentsettings.AgyOrcaAllowRule)
	if err := os.WriteFile(agyReplaceFile, []byte(agyRewritten), 0o600); err != nil {
		t.Fatalf("rewrite agyReplaceFile: %v", err)
	}
	agyEntries, _ := os.ReadDir(filepath.Join(realTmp, "journal-agy-replace", "receipts"))
	var agyReceipt contract.Receipt
	for _, en := range agyEntries {
		raw, _ := os.ReadFile(filepath.Join(realTmp, "journal-agy-replace", "receipts", en.Name())) //nolint:gosec // temp receipt
		var cand contract.Receipt
		if err := json.Unmarshal(raw, &cand); err == nil && cand.Outcome == contract.OutcomeVerified {
			agyReceipt = cand
		}
	}
	if agyReceipt.RunID == "" || len(agyReceipt.Changes) != 1 || agyReceipt.Changes[0].Backup == "" {
		t.Fatalf("unexpected agyReceipt: %+v", agyReceipt)
	}
	agyRef := agyReceipt.Changes[0].Backup
	agyRTx := &revertTx{
		declared: map[string]bool{agyReplaceFile: true},
		backups:  map[contract.BackupRef][]byte{agyRef: origAgy},
		backupMeta: map[contract.BackupRef]backupMetaEntry{
			agyRef: {mode: 0o640, owner: contract.Owner{UID: os.Getuid(), GID: os.Getgid()}},
		},
	}
	if err := agentsettings.New(agyFH).Revert(ctx, agyRTx, agyReceipt); err != nil {
		t.Fatalf("Revert(rewritten agy replace): %v", err)
	}
	gotAgy, err := os.ReadFile(agyReplaceFile) //nolint:gosec // temp settings
	if err != nil {
		t.Fatalf("read agyReplaceFile: %v", err)
	}
	if !strings.Contains(string(gotAgy), `"agentMode": "plan"`) ||
		!strings.Contains(string(gotAgy), `"custom-rule"`) ||
		!strings.Contains(string(gotAgy), `"lastOpened": 99`) ||
		strings.Contains(string(gotAgy), agentsettings.AgyOrcaAllowRule) {
		t.Fatalf("agyReplaceFile after Revert unexpected:\n%s", gotAgy)
	}
	agyInfo, err := os.Stat(agyReplaceFile)
	if err != nil || agyInfo.Mode().Perm() != 0o640 {
		t.Fatalf("agyReplaceFile mode after Revert = (%v, %v), want 0640", agyInfo, err)
	}
}
