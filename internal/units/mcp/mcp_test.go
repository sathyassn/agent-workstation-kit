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
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/mcp"
)

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type revertTx struct {
	declared     map[string]bool
	backups      map[contract.BackupRef][]byte
	backupMeta   map[contract.BackupRef]mcp.FileMetadata
	failOnPath   string
	failedOnce   bool
	events       []contract.Event
	writtenPerms map[string]fs.FileMode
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

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.failOnPath != "" && path == r.failOnPath && !r.failedOnce {
		r.failedOnce = true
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
	r.writtenPerms[path] = perm
	return nil
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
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

func TestCatalogPinsStdioVersionsAndDisablesChatConnectorsByDefault(t *testing.T) {
	t.Parallel()
	// Default embedded catalog must pass strict validation (AC-1 & AC-2).
	cat, err := mcp.LoadDefaultCatalog()
	if err != nil {
		t.Fatalf("LoadDefaultCatalog: %v", err)
	}
	for _, s := range cat.Servers {
		if s.Kind == mcp.KindChatConnector && s.DefaultEnabled {
			t.Fatalf("chat connector %q must be off by default", s.ID)
		}
	}

	// AC-1: Floating @latest or unpinned stdio server MUST be rejected.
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
			"args_missing_version_pin",
			`schema_version = 1
[[mcp_server]]
id = "bad"
kind = "coding"
transport = "stdio"
command = "npx"
args = ["-y", "@example/mcp"]
version = "1.0.0"`,
		},
	} {
		if _, err := mcp.ParseCatalog([]byte(bad.toml)); !errors.Is(err, mcp.ErrUnpinnedVersion) {
			t.Fatalf("ParseCatalog(%s) = %v, want ErrUnpinnedVersion", bad.name, err)
		}
	}

	// AC-2: Chat-account connector refused by default in coding-agent sessions,
	// allowed only when mcp.allow_chat_connectors=on is explicitly set.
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
}

func TestMultiHomeApplyVerifyAndInterruptedRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	wskitDir := filepath.Join(realTmp, "wskit")
	codexDir := filepath.Join(realTmp, "codex")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{wskitDir, codexDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	manifestPath := filepath.Join(wskitDir, "mcp.toml")
	claudePath := filepath.Join(realTmp, "claude.json")
	codexPath := filepath.Join(codexDir, "config.toml")

	// Preserve unrelated large JSON integers and user-defined MCP servers in ~/.claude.json,
	// and foreign TOML keys in ~/.codex/config.toml!
	origClaude := []byte("{\n  \"largeId\": 9007199254740993,\n  \"mcpServers\": {\n    \"user-custom\": {\"command\": \"my-server\"}\n  }\n}\n")
	origCodex := []byte("model = \"o3\"\n")
	const origMode fs.FileMode = 0o640
	if err := os.WriteFile(claudePath, origClaude, 0o600); err != nil {
		t.Fatalf("write claude: %v", err)
	}
	if err := os.Chmod(claudePath, origMode); err != nil {
		t.Fatalf("chmod claude: %v", err)
	}
	if err := os.WriteFile(codexPath, origCodex, 0o600); err != nil {
		t.Fatalf("write codex: %v", err)
	}

	host, err := mcp.NewOSHost(
		mcp.WithManifestPath(manifestPath),
		mcp.WithClaudeConfigPath(claudePath),
		mcp.WithCodexConfigPath(codexPath),
	)
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	u := mcp.New(host)
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    lockPath,
		Scope:       contract.ScopeUser,
		Containment: platformtest.NewContainment(platformtest.NewProcessTable("boot-epc012-mcp")),
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc012-mcp"}},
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

	// Verify exact JSON integer + user-custom server preserved in Claude JSON,
	// foreign TOML preserved in Codex TOML, and Verify passes!
	gotClaude, err := os.ReadFile(claudePath) //nolint:gosec // temp file
	if err != nil {
		t.Fatalf("read claude: %v", err)
	}
	for _, want := range []string{"9007199254740993", `"user-custom"`, `"@upstash/context7-mcp@1.0.21"`, `"https://api.githubcopilot.com/mcp/"`} {
		if !strings.Contains(string(gotClaude), want) {
			t.Fatalf("claude.json missing %q:\n%s", want, gotClaude)
		}
	}
	gotCodex, err := os.ReadFile(codexPath) //nolint:gosec // temp file
	if err != nil || !bytes.HasPrefix(gotCodex, origCodex) || !strings.Contains(string(gotCodex), "[mcp_servers.context7]") {
		t.Fatalf("codex config.toml unexpected: err=%v\n%s", err, gotCodex)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// Load real receipt + durable backups and simulate mid-revert interruption
	// AFTER restoring codexPath and BEFORE restoring claudePath!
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
		failOnPath: claudePath,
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

	// First Revert restores codexPath (reverse order), then fails on claudePath!
	freshUnit := mcp.New(host)
	if err := freshUnit.Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected mid-revert interruption on claudePath")
	}
	if midCodex, _ := os.ReadFile(codexPath); !bytes.Equal(midCodex, origCodex) { //nolint:gosec // temp file
		t.Fatalf("expected codexPath already restored at interruption point, got %q", midCodex)
	}
	if midClaude, _ := os.ReadFile(claudePath); bytes.Equal(midClaude, origClaude) { //nolint:gosec // temp file
		t.Fatal("expected claudePath still un-reverted before resume")
	}

	// Resume from durable state with a brand-new Unit -> completes full revert!
	resumedUnit := mcp.New(host)
	if err := resumedUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("resumed Revert: %v", err)
	}
	if got, _ := os.ReadFile(claudePath); !bytes.Equal(got, origClaude) { //nolint:gosec // temp file
		t.Fatalf("restored claudePath mismatch: got=%q want=%q", got, origClaude)
	}
	if info, err := os.Stat(claudePath); err != nil || info.Mode().Perm() != origMode {
		t.Fatalf("restored claudePath mode = %o (err=%v), want %o", info.Mode().Perm(), err, origMode)
	}
	if _, err := os.Stat(manifestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected manifestPath removed on Revert, got err=%v", err)
	}
	if err := resumedUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}
