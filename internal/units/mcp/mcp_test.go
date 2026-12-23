package mcp_test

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
	"github.com/sathyassn/agent-workstation-kit/internal/units/mcp"
)

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type recordingSink struct {
	events []contract.Event
}

func (s *recordingSink) Deliver(e contract.Event) { s.events = append(s.events, e) }

type revertTx struct {
	declared     map[string]bool
	backups      map[contract.BackupRef][]byte
	backupMeta   map[contract.BackupRef]mcp.FileMetadata
	failOnPath   string
	failedPaths  map[string]bool
	events       []contract.Event
	writtenPerms map[string]fs.FileMode
	writtenOwner map[string]contract.Owner
}

var (
	_ contract.Tx          = (*revertTx)(nil)
	_ mcp.BackupReader     = (*revertTx)(nil)
	_ mcp.BackupMetaReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) BackupMeta(ref contract.BackupRef) (mcp.FileMetadata, bool) {
	m, ok := r.backupMeta[ref]
	return m, ok
}

func (r *revertTx) shouldFail(path string) bool {
	if r.failOnPath == "" || r.failOnPath != path {
		return false
	}
	if r.failedPaths == nil {
		r.failedPaths = map[string]bool{}
	}
	if r.failedPaths[path] {
		return false
	}
	r.failedPaths[path] = true
	return true
}

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert write interruption")
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if r.writtenPerms == nil {
		r.writtenPerms = map[string]fs.FileMode{}
	}
	if r.writtenOwner == nil {
		r.writtenOwner = map[string]contract.Owner{}
	}
	r.writtenPerms[path] = perm
	r.writtenOwner[path] = owner
	return nil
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

func TestCatalogPinsStdioVersionsJSONNullAndCollisionGuards(t *testing.T) {
	t.Parallel()
	cat, err := mcp.LoadDefaultCatalog()
	if err != nil {
		t.Fatalf("LoadDefaultCatalog: %v", err)
	}
	for _, s := range cat.Servers {
		if s.Kind == mcp.KindChatConnector && s.DefaultEnabled {
			t.Fatalf("chat connector %q must be off by default", s.ID)
		}
	}

	// AC-1: Floating @latest, version range, and unversioned npx package +
	// trailing version arg MUST all be rejected!
	for _, bad := range []struct {
		name string
		toml string
	}{
		{
			"floating_latest",
			`schema_version = 1
[[mcp_server]]
id = "bad"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "@example/mcp@latest"]
version = "1.0.0"`,
		},
		{
			"unpinned_range_version",
			`schema_version = 1
[[mcp_server]]
id = "bad"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "@example/mcp@^1.0.0"]
version = "^1.0.0"`,
		},
		{
			"unversioned_npx_pkg_with_trailing_version_arg",
			`schema_version = 1
[[mcp_server]]
id = "bad"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "@example/mcp", "1.0.0"]
version = "1.0.0"`,
		},
		{
			"multiple_p_flags_one_unpinned",
			`schema_version = 1
[[mcp_server]]
id = "bad"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "-p", "@example/a@1.0.0", "-p", "@example/b", "mcp-bin"]
version = "1.0.0"`,
		},
		{
			"package_equals_unpinned",
			`schema_version = 1
[[mcp_server]]
id = "bad"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "--package=@example/mcp", "mcp-bin"]
version = "1.0.0"`,
		},
		{
			"unsupported_npx_flag",
			`schema_version = 1
[[mcp_server]]
id = "bad"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "--shell-auto-fallback", "@example/mcp@1.0.0"]
version = "1.0.0"`,
		},
		{
			"local_relative_path_package",
			`schema_version = 1
[[mcp_server]]
id = "bad"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "./local-pkg@1.0.0"]
version = "1.0.0"`,
		},
		{
			"file_url_package",
			`schema_version = 1
[[mcp_server]]
id = "bad"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "file:../pkg@1.0.0"]
version = "1.0.0"`,
		},
		{
			"git_url_package",
			`schema_version = 1
[[mcp_server]]
id = "bad"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "git+https://example.invalid/org/pkg.git@1.0.0"]
version = "1.0.0"`,
		},
	} {
		if _, err := mcp.ParseCatalog([]byte(bad.toml)); !errors.Is(err, mcp.ErrUnpinnedVersion) {
			t.Fatalf("ParseCatalog(%s) = %v, want ErrUnpinnedVersion", bad.name, err)
		}
	}

	// Valid multi-package pinned npx invocation MUST pass.
	if _, err := mcp.ParseCatalog([]byte(`schema_version = 1
[[mcp_server]]
id = "good-multi"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "-p", "@example/a@1.0.0", "--package=@example/b@2.3.4", "mcp-bin"]
version = "1.0.0"`)); err != nil {
		t.Fatalf("ParseCatalog(valid multi -p): %v", err)
	}

	// AC-2: Chat-account connector refused by default; allowed when opted in.
	if _, _, err := mcp.ParseConfig(cat, nil, map[contract.ConfigKey]string{
		mcp.ConfigKeyAdd: "chat-workspace",
	}); !errors.Is(err, mcp.ErrChatConnectorDisabled) {
		t.Fatalf("ParseConfig(chat-workspace default) = %v, want ErrChatConnectorDisabled", err)
	}
	cfg, _, err := mcp.ParseConfig(cat, nil, map[contract.ConfigKey]string{
		mcp.ConfigKeyAdd:                 "chat-workspace",
		mcp.ConfigKeyAllowChatConnectors: "on",
	})
	if err != nil || len(cfg.Enabled) != 1 || cfg.Enabled[0] != "chat-workspace" {
		t.Fatalf("ParseConfig(chat-workspace opted in) = (%+v, %v)", cfg, err)
	}

	ctx7, _ := cat.Lookup("context7")

	// JSON null safety: top-level null rejected without panic; {"mcpServers": null} merged cleanly.
	if _, err := mcp.MergeClaudeJSON([]byte("null\n"), []mcp.Server{ctx7}, nil, nil); !errors.Is(err, mcp.ErrInvalidConfig) {
		t.Fatalf("MergeClaudeJSON(top-level null) = %v, want ErrInvalidConfig", err)
	}
	mergedNull, err := mcp.MergeClaudeJSON([]byte(`{"mcpServers": null}`), []mcp.Server{ctx7}, nil, nil)
	if err != nil {
		t.Fatalf("MergeClaudeJSON(mcpServers null): %v", err)
	}
	if err := mcp.ValidateClaudeJSON(mergedNull); err != nil {
		t.Fatalf("ValidateClaudeJSON: %v", err)
	}
	if strings.Contains(string(mergedNull), "disableClaudeAiConnectors") {
		t.Fatalf("disableClaudeAiConnectors belongs in settings.json, not .claude.json:\n%s", mergedNull)
	}

	// AC-2: Claude settings.json holds disableClaudeAiConnectors (true by default, false on opt-in).
	if _, err := mcp.MergeClaudeSettingsJSON([]byte("null\n"), false); !errors.Is(err, mcp.ErrInvalidConfig) {
		t.Fatalf("MergeClaudeSettingsJSON(top-level null) = %v, want ErrInvalidConfig", err)
	}
	settingsDefault, err := mcp.MergeClaudeSettingsJSON([]byte(`{"theme":"dark"}`), false)
	if err != nil {
		t.Fatalf("MergeClaudeSettingsJSON(default): %v", err)
	}
	if err := mcp.ValidateClaudeSettingsJSON(settingsDefault, true); err != nil {
		t.Fatalf("ValidateClaudeSettingsJSON(default): %v", err)
	}
	settingsOptIn, err := mcp.MergeClaudeSettingsJSON(settingsDefault, true)
	if err != nil {
		t.Fatalf("MergeClaudeSettingsJSON(opt-in): %v", err)
	}
	if err := mcp.ValidateClaudeSettingsJSON(settingsOptIn, false); err != nil {
		t.Fatalf("ValidateClaudeSettingsJSON(opt-in): %v", err)
	}

	// User server ID collision refused in BOTH Claude JSON and Codex TOML!
	if _, err := mcp.MergeClaudeJSON([]byte(`{"mcpServers":{"context7":{"command":"custom"}}}`), []mcp.Server{ctx7}, nil, nil); !errors.Is(err, mcp.ErrServerCollision) {
		t.Fatalf("MergeClaudeJSON(user collision) = %v, want ErrServerCollision", err)
	}
	if err := mcp.CheckCodexCollisions("[mcp_servers.context7]\ncommand = \"custom\"\n", []mcp.Server{ctx7}); !errors.Is(err, mcp.ErrServerCollision) {
		t.Fatalf("CheckCodexCollisions(user collision) = %v, want ErrServerCollision", err)
	}
}

func TestPerHomeOwnershipRefusesCollisionInNewlyAddedHome(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	wskitDir := filepath.Join(realTmp, "wskit")
	claudeDir1 := filepath.Join(realTmp, "claude-1")
	claudeDir2 := filepath.Join(realTmp, "claude-2")
	codexDir1 := filepath.Join(realTmp, "codex-1")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{wskitDir, claudeDir1, claudeDir2, codexDir1, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	manifestPath := filepath.Join(wskitDir, "mcp.toml")
	claudePath1 := filepath.Join(realTmp, "claude-1.json")
	claudePath2 := filepath.Join(realTmp, "claude-2.json")
	claudeSettings1 := filepath.Join(claudeDir1, "settings.json")
	claudeSettings2 := filepath.Join(claudeDir2, "settings.json")
	codexPath1 := filepath.Join(codexDir1, "config.toml")

	// Apply context7 to home 1 only first.
	host1, err := mcp.NewOSHost(
		mcp.WithManifestPath(manifestPath),
		mcp.WithClaudeConfigPaths(claudePath1),
		mcp.WithClaudeSettingsPaths(claudeSettings1),
		mcp.WithCodexConfigPaths(codexPath1),
	)
	if err != nil {
		t.Fatalf("NewOSHost(1): %v", err)
	}
	u1 := mcp.New(host1)
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc012-owner")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc012-owner"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	plan1, err := eng.Plan(ctx, u1, contract.Inputs{Config: map[contract.ConfigKey]string{
		mcp.ConfigKeyEnabled: "context7",
	}})
	if err != nil {
		t.Fatalf("Plan(1): %v", err)
	}
	if err := eng.Apply(ctx, u1, plan1); err != nil {
		t.Fatalf("Apply(1): %v", err)
	}

	// Now add a second home that already has a user-defined "context7" entry.
	// Even though home 1 owns "context7", home 2 does NOT -> MUST fail with ErrServerCollision!
	if err := os.WriteFile(claudePath2, []byte(`{"mcpServers":{"context7":{"command":"my-user-ctx7"}}}`), 0o600); err != nil {
		t.Fatalf("write claudePath2: %v", err)
	}
	host2, err := mcp.NewOSHost(
		mcp.WithManifestPath(manifestPath),
		mcp.WithClaudeConfigPaths(claudePath1, claudePath2),
		mcp.WithClaudeSettingsPaths(claudeSettings1, claudeSettings2),
		mcp.WithCodexConfigPaths(codexPath1),
	)
	if err != nil {
		t.Fatalf("NewOSHost(2): %v", err)
	}
	if _, err := mcp.New(host2).Plan(ctx, contract.Inputs{}); !errors.Is(err, mcp.ErrServerCollision) {
		t.Fatalf("Plan(added home with user context7) = %v, want ErrServerCollision", err)
	}

	// Subset apply targeting only home 2 (removing context7) MUST:
	// (1) NOT remove home 2's user-defined "context7" (since home 2 never owned it), AND
	// (2) PRESERVE home 1's Manifest.OwnedByHome entry instead of dropping it!
	hostSubset, err := mcp.NewOSHost(
		mcp.WithManifestPath(manifestPath),
		mcp.WithClaudeConfigPaths(claudePath2),
		mcp.WithClaudeSettingsPaths(claudeSettings2),
		mcp.WithCodexConfigPaths(codexPath1),
	)
	if err != nil {
		t.Fatalf("NewOSHost(subset): %v", err)
	}
	uSub := mcp.New(hostSubset)
	planSub, err := eng.Plan(ctx, uSub, contract.Inputs{Config: map[contract.ConfigKey]string{
		mcp.ConfigKeyRemove: "context7",
	}})
	if err != nil {
		t.Fatalf("Plan(subset remove): %v", err)
	}
	if err := eng.Apply(ctx, uSub, planSub); err != nil {
		t.Fatalf("Apply(subset remove): %v", err)
	}
	gotClaude2, err := os.ReadFile(claudePath2) //nolint:gosec // temp file
	if err != nil {
		t.Fatalf("read claudePath2: %v", err)
	}
	if !strings.Contains(string(gotClaude2), `"my-user-ctx7"`) {
		t.Fatalf("subset remove deleted user-defined context7 in home 2:\n%s", gotClaude2)
	}
	rawM, err := os.ReadFile(manifestPath) //nolint:gosec // temp file
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	parsedM, err := mcp.ParseManifestState(rawM)
	if err != nil {
		t.Fatalf("ParseManifestState: %v", err)
	}
	if got := parsedM.OwnedByHome[claudePath1]; len(got) != 1 || got[0] != "context7" {
		t.Fatalf("omitted home %s ownership lost after subset apply: got=%v", claudePath1, got)
	}
}

func TestMultiHomeApplyHandoversVerifyAndEveryBoundaryRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	wskitDir := filepath.Join(realTmp, "wskit")
	claudeDir1 := filepath.Join(realTmp, "claude-1")
	claudeDir2 := filepath.Join(realTmp, "claude-2")
	codexDir1 := filepath.Join(realTmp, "codex-1")
	codexDir2 := filepath.Join(realTmp, "codex-2")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{wskitDir, claudeDir1, claudeDir2, codexDir1, codexDir2, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	manifestPath := filepath.Join(wskitDir, "mcp.toml")
	claudePath1 := filepath.Join(realTmp, "claude-1.json")
	claudePath2 := filepath.Join(realTmp, "claude-2.json")
	claudeSettings1 := filepath.Join(claudeDir1, "settings.json")
	claudeSettings2 := filepath.Join(claudeDir2, "settings.json")
	codexPath1 := filepath.Join(codexDir1, "config.toml")
	codexPath2 := filepath.Join(codexDir2, "config.toml")

	origClaude1 := []byte("{\n  \"largeId\": 9007199254740993,\n  \"mcpServers\": {\n    \"user-custom\": {\"command\": \"my-server\"}\n  }\n}\n")
	origClaude2 := []byte("{\"mcpServers\": null}\n")
	origSettings1 := []byte("{\"theme\": \"dark\"}\n")
	origSettings2 := []byte("{}\n")
	origCodex1 := []byte("model = \"example-model-a\"\n")
	origCodex2 := []byte("model = \"example-model-b\"\n")
	const origMode fs.FileMode = 0o640

	for path, data := range map[string][]byte{
		claudePath1:     origClaude1,
		claudePath2:     origClaude2,
		claudeSettings1: origSettings1,
		claudeSettings2: origSettings2,
		codexPath1:      origCodex1,
		codexPath2:      origCodex2,
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		if err := os.Chmod(path, origMode); err != nil {
			t.Fatalf("chmod %s: %v", path, err)
		}
	}

	host, err := mcp.NewOSHost(
		mcp.WithManifestPath(manifestPath),
		mcp.WithClaudeConfigPaths(claudePath1, claudePath2),
		mcp.WithClaudeSettingsPaths(claudeSettings1, claudeSettings2),
		mcp.WithCodexConfigPaths(codexPath1, codexPath2),
	)
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	u := mcp.New(host)
	sink := &recordingSink{}
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Sink:            sink,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc012-mcp")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc012-mcp"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	plan, err := eng.Plan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		mcp.ConfigKeyEnabled: "context7,github",
	}})
	if err != nil {
		t.Fatalf("engine.Plan: %v", err)
	}
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("engine.Apply: %v", err)
	}

	// Assert per-home sign-in hand-over events emitted for every Claude + Codex home!
	handoverHomes := map[string]bool{}
	for _, ev := range sink.events {
		if ev.Kind == contract.EventHandover && ev.Unit == contract.UnitMCP {
			for _, hp := range []string{claudePath1, claudePath2, codexPath1, codexPath2} {
				if strings.Contains(ev.Text, "["+hp+"]") {
					handoverHomes[hp] = true
				}
			}
		}
	}
	for _, hp := range []string{claudePath1, claudePath2, codexPath1, codexPath2} {
		if !handoverHomes[hp] {
			t.Fatalf("missing per-home EventHandover for %s; events=%+v", hp, sink.events)
		}
	}

	// Verify AC-2 disableClaudeAiConnectors=true in settings.json (NOT .claude.json),
	// preserved large JSON integer + user-custom server, and complete TOML/JSON validity!
	for _, cp := range []string{claudePath1, claudePath2} {
		got, err := os.ReadFile(cp) //nolint:gosec // temp file
		if err != nil {
			t.Fatalf("read %s: %v", cp, err)
		}
		if err := mcp.ValidateClaudeJSON(got); err != nil {
			t.Fatalf("ValidateClaudeJSON(%s): %v", cp, err)
		}
		if strings.Contains(string(got), "disableClaudeAiConnectors") {
			t.Fatalf("%s must not contain disableClaudeAiConnectors:\n%s", cp, got)
		}
	}
	for _, sp := range []string{claudeSettings1, claudeSettings2} {
		got, err := os.ReadFile(sp) //nolint:gosec // temp file
		if err != nil {
			t.Fatalf("read %s: %v", sp, err)
		}
		if err := mcp.ValidateClaudeSettingsJSON(got, true); err != nil {
			t.Fatalf("ValidateClaudeSettingsJSON(%s): %v", sp, err)
		}
	}
	if got1, _ := os.ReadFile(claudePath1); !strings.Contains(string(got1), "9007199254740993") || !strings.Contains(string(got1), `"user-custom"`) { //nolint:gosec // temp file
		t.Fatalf("claude-1.json lost unrelated data:\n%s", got1)
	}
	for _, xp := range []string{codexPath1, codexPath2} {
		got, err := os.ReadFile(xp) //nolint:gosec // temp file
		if err != nil {
			t.Fatalf("read %s: %v", xp, err)
		}
		if err := mcp.ValidateCodexTOML(got); err != nil {
			t.Fatalf("ValidateCodexTOML(%s): %v", xp, err)
		}
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// Load real receipt + durable backups and test interruption at EACH undo boundary!
	entries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 receipt, got %v err=%v", entries, err)
	}
	rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", entries[0].Name())) //nolint:gosec // temp receipt
	if err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	var receipt contract.Receipt
	if err := json.Unmarshal(rawReceipt, &receipt); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	backupDir := filepath.Join(journalDir, "backups", string(receipt.RunID))
	rawManifest, err := os.ReadFile(filepath.Join(backupDir, "manifest.json")) //nolint:gosec // temp manifest
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest engine.Manifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	entryByPath := map[string]engine.ManifestEntry{}
	for _, en := range manifest.Entries {
		if en.Kind == engine.KindFile && en.Data != "" {
			entryByPath[en.Path] = en
		}
	}

	desc, _ := u.Describe(ctx)
	rtx := &revertTx{
		declared:   map[string]bool{},
		backups:    map[contract.BackupRef][]byte{},
		backupMeta: map[contract.BackupRef]mcp.FileMetadata{},
	}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}
	for _, ch := range receipt.Changes {
		if ch.Action == contract.ActionReplace {
			en := entryByPath[ch.Target]
			b, err := os.ReadFile(filepath.Join(backupDir, en.Data)) //nolint:gosec // temp backup
			if err != nil {
				t.Fatalf("read backup: %v", err)
			}
			rtx.backups[ch.Backup] = b
			rtx.backupMeta[ch.Backup] = mcp.FileMetadata{
				Mode:  en.Mode,
				Owner: contract.Owner{UID: en.UID, GID: en.GID},
			}
		}
	}

	// Interrupt at EACH undo boundary (codex2, codex1, settings2, settings1, claude2, claude1, manifest)!
	for _, failTarget := range []string{codexPath2, codexPath1, claudeSettings2, claudeSettings1, claudePath2, claudePath1, manifestPath} {
		rtx.failOnPath = failTarget
		if err := mcp.New(host).Revert(ctx, rtx, receipt); err == nil {
			t.Fatalf("expected injected interruption on %s", failTarget)
		}
	}
	rtx.failOnPath = ""
	if err := mcp.New(host).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("final resumed Revert: %v", err)
	}

	// Confirm every home restored byte-for-byte with recorded 0640 mode and owner!
	for path, want := range map[string][]byte{
		claudePath1:     origClaude1,
		claudePath2:     origClaude2,
		claudeSettings1: origSettings1,
		claudeSettings2: origSettings2,
		codexPath1:      origCodex1,
		codexPath2:      origCodex2,
	} {
		if got, _ := os.ReadFile(path); !bytes.Equal(got, want) { //nolint:gosec // temp file
			t.Fatalf("restored %s mismatch: got=%q want=%q", path, got, want)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != origMode {
			t.Fatalf("restored %s mode = %o (err=%v), want %o", path, info.Mode().Perm(), err, origMode)
		}
		wantOwner := contract.Owner{UID: entryByPath[path].UID, GID: entryByPath[path].GID}
		if gotOwner := rtx.writtenOwner[path]; gotOwner != wantOwner {
			t.Fatalf("restored %s owner = %+v, want %+v", path, gotOwner, wantOwner)
		}
	}
	if _, err := os.Stat(manifestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected manifestPath removed on Revert, got err=%v", err)
	}
	if err := mcp.New(host).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}
