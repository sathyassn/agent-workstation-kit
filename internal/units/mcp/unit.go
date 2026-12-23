package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Check names reported by Verify.
const (
	CheckManifest       = "mcp.manifest"
	CheckClaudeJSON     = "mcp.claude_config"
	CheckClaudeSettings = "mcp.claude_settings"
	CheckCodexTOML      = "mcp.codex_config"
)

const (
	filePerm       fs.FileMode = 0o600
	fullModeMask   fs.FileMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	maxCachedPlans int         = 32
)

// FileState summarises a target file inspected without following symlinks.
type FileState struct {
	Exists   bool
	Regular  bool
	Symlink  bool
	Mode     fs.FileMode
	HasOwner bool
	Owner    contract.Owner
	Data     []byte
}

// FileMetadata holds recorded permissions and ownership from an engine backup
// manifest entry.
type FileMetadata struct {
	Mode  fs.FileMode
	Owner contract.Owner
}

// Host abstracts filesystem and catalog access across all agent config homes.
type Host interface {
	Catalog() *Catalog
	ManifestPath() string
	ClaudeConfigPaths() []string
	ClaudeSettingsPaths() []string
	CodexConfigPaths() []string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
}

// BackupReader is the optional backup-lookup capability supplied by a revert Tx.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// BackupMetaReader is the optional metadata-lookup capability supplied by a
// manifest-backed revert Tx.
type BackupMetaReader interface {
	BackupMeta(ref contract.BackupRef) (FileMetadata, bool)
}

// OSHost is the default Host backed by the local filesystem and embedded catalog.
type OSHost struct {
	catalog             *Catalog
	manifestPath        string
	claudeConfigPaths   []string
	claudeSettingsPaths []string
	codexConfigPaths    []string
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithCatalog overrides the default embedded registry/mcp.toml catalog.
func WithCatalog(c *Catalog) OSHostOption { return func(h *OSHost) { h.catalog = c } }

// WithManifestPath overrides ~/.config/wskit/mcp.toml.
func WithManifestPath(p string) OSHostOption { return func(h *OSHost) { h.manifestPath = p } }

// WithClaudeConfigPath sets a single Claude JSON config path.
func WithClaudeConfigPath(p string) OSHostOption {
	return func(h *OSHost) { h.claudeConfigPaths = []string{p} }
}

// WithClaudeConfigPaths configures multiple Claude profile home config paths.
func WithClaudeConfigPaths(paths ...string) OSHostOption {
	return func(h *OSHost) { h.claudeConfigPaths = slices.Clone(paths) }
}

// WithClaudeSettingsPath sets a single Claude settings.json path.
func WithClaudeSettingsPath(p string) OSHostOption {
	return func(h *OSHost) { h.claudeSettingsPaths = []string{p} }
}

// WithClaudeSettingsPaths configures multiple Claude profile settings.json paths.
func WithClaudeSettingsPaths(paths ...string) OSHostOption {
	return func(h *OSHost) { h.claudeSettingsPaths = slices.Clone(paths) }
}

// WithCodexConfigPath sets a single Codex TOML config path.
func WithCodexConfigPath(p string) OSHostOption {
	return func(h *OSHost) { h.codexConfigPaths = []string{p} }
}

// WithCodexConfigPaths configures multiple Codex profile home config paths.
func WithCodexConfigPaths(paths ...string) OSHostOption {
	return func(h *OSHost) { h.codexConfigPaths = slices.Clone(paths) }
}

// NewOSHost constructs an OSHost with default agent config home paths.
func NewOSHost(opts ...OSHostOption) (*OSHost, error) {
	cat, err := LoadDefaultCatalog()
	if err != nil {
		return nil, err
	}
	home, _ := os.UserHomeDir()
	h := &OSHost{
		catalog:             cat,
		manifestPath:        filepath.Join(home, ".config", "wskit", "mcp.toml"),
		claudeConfigPaths:   []string{filepath.Join(home, ".claude.json")},
		claudeSettingsPaths: []string{filepath.Join(home, ".claude", "settings.json")},
		codexConfigPaths:    []string{filepath.Join(home, ".codex", "config.toml")},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h, nil
}

// Catalog returns the loaded MCP server catalog.
func (h *OSHost) Catalog() *Catalog { return h.catalog }

// ManifestPath returns ~/.config/wskit/mcp.toml.
func (h *OSHost) ManifestPath() string { return h.manifestPath }

// ClaudeConfigPaths returns all managed Claude JSON config paths.
func (h *OSHost) ClaudeConfigPaths() []string { return slices.Clone(h.claudeConfigPaths) }

// ClaudeSettingsPaths returns all managed Claude settings.json paths.
func (h *OSHost) ClaudeSettingsPaths() []string { return slices.Clone(h.claudeSettingsPaths) }

// CodexConfigPaths returns all managed Codex TOML config paths.
func (h *OSHost) CodexConfigPaths() []string { return slices.Clone(h.codexConfigPaths) }

// Owner returns the current process UID/GID as a contract.Owner.
func (h *OSHost) Owner(ctx context.Context) (contract.Owner, error) {
	if err := ctx.Err(); err != nil {
		return contract.Owner{}, fmt.Errorf("owner: %w", err)
	}
	u, err := user.Current()
	if err != nil {
		return contract.Owner{}, fmt.Errorf("current user: %w", err)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return contract.Owner{}, fmt.Errorf("parse uid %q: %w", u.Uid, err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return contract.Owner{}, fmt.Errorf("parse gid %q: %w", u.Gid, err)
	}
	return contract.Owner{UID: uid, GID: gid}, nil
}

// ReadFile inspects path with Lstat and reads its bytes if it is a regular file.
func (h *OSHost) ReadFile(ctx context.Context, path string) (FileState, error) {
	if err := ctx.Err(); err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileState{Exists: false}, nil
		}
		return FileState{}, fmt.Errorf("lstat %s: %w", path, err)
	}
	st := FileState{
		Exists:  true,
		Regular: info.Mode().IsRegular(),
		Symlink: info.Mode()&os.ModeSymlink != 0,
		Mode:    info.Mode() & fullModeMask,
	}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		st.HasOwner = true
		st.Owner = contract.Owner{UID: int(sys.Uid), GID: int(sys.Gid)}
	}
	if !st.Regular || st.Symlink {
		return st, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // owned agent config path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

type homePlan struct {
	path   string
	before FileState
	after  []byte
}

type planBundle struct {
	cfg            Config
	servers        []Server
	manifestPath   string
	manifestBefore FileState
	manifestAfter  []byte
	claudeHomes    []homePlan
	claudeSettings []homePlan
	codexHomes     []homePlan
	codexBlock     contract.ManagedBlock
	blockers       []string
	changes        []contract.Change
}

// Unit implements contract.Unit for contract.UnitMCP (EPC-012).
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs an mcp Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitMCP.
func (u *Unit) ID() contract.UnitID { return contract.UnitMCP }

// Describe returns static metadata and owned paths across every agent config home.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	paths := []string{u.host.ManifestPath()}
	paths = append(paths, u.host.ClaudeConfigPaths()...)
	paths = append(paths, u.host.ClaudeSettingsPaths()...)
	paths = append(paths, u.host.CodexConfigPaths()...)
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeUser,
		DependsOn:      []contract.UnitID{contract.UnitAgentSettings},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     paths,
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports whether the managed MCP manifest exists on the host.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	st, err := u.host.ReadFile(ctx, u.host.ManifestPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	return contract.Status{Unit: u.ID(), Applied: st.Exists && st.Regular && !st.Symlink, Drift: []string{}}, nil
}

// Plan resolves MCP server additions/removals against registry/mcp.toml,
// enforces exact stdio version pins (AC-1), chat-connector default-off policy
// including Claude disableClaudeAiConnectors (AC-2), user server collision
// refusal, and complete JSON/TOML validation across every configured profile home.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	cat := u.host.Catalog()
	manifestPath := u.host.ManifestPath()
	claudePaths := u.host.ClaudeConfigPaths()
	claudeSettingsPaths := u.host.ClaudeSettingsPaths()
	codexPaths := u.host.CodexConfigPaths()

	blockers := []string{}
	allTargets := make([]string, 0, 1+len(claudePaths)+len(claudeSettingsPaths)+len(codexPaths))
	allTargets = append(allTargets, manifestPath)
	allTargets = append(allTargets, claudePaths...)
	allTargets = append(allTargets, claudeSettingsPaths...)
	allTargets = append(allTargets, codexPaths...)
	for _, target := range allTargets {
		dir := filepath.Dir(target)
		dirSt, err := u.host.ReadFile(ctx, dir)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if !dirSt.Exists {
			blockers = append(blockers, dir+" directory does not exist")
		} else if dirSt.Symlink || dirSt.Regular {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a directory", u.ID(), ErrInvalidConfig, dir)
		}
	}

	manifestBefore, err := u.host.ReadFile(ctx, manifestPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if manifestBefore.Exists && (manifestBefore.Symlink || !manifestBefore.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, manifestPath)
	}
	existingManifest, err := ParseManifestState(manifestBefore.Data)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	existingEnabled := existingManifest.Enabled

	cfg, nonDefaults, err := ParseConfig(cat, existingEnabled, in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}

	enabledSet := make(map[string]bool, len(cfg.Enabled))
	servers := make([]Server, 0, len(cfg.Enabled))
	for _, id := range cfg.Enabled {
		enabledSet[id] = true
		srv, _ := cat.Lookup(id)
		servers = append(servers, srv)
	}
	nextOwnedByHome := make(map[string][]string, len(existingManifest.OwnedByHome)+len(claudePaths)+len(codexPaths))
	for homePath, owned := range existingManifest.OwnedByHome {
		nextOwnedByHome[homePath] = slices.Clone(owned)
	}
	for _, cp := range claudePaths {
		nextOwnedByHome[cp] = slices.Clone(cfg.Enabled)
	}
	for _, xp := range codexPaths {
		nextOwnedByHome[xp] = slices.Clone(cfg.Enabled)
	}
	manifestAfter := RenderManifestState(cfg.Enabled, nextOwnedByHome)
	changes := make([]contract.Change, 0, len(allTargets))
	changes = append(changes, fileChange(manifestPath, manifestBefore, manifestAfter))

	claudeHomes := make([]homePlan, 0, len(claudePaths))
	for _, cp := range claudePaths {
		before, err := u.host.ReadFile(ctx, cp)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if before.Exists && (before.Symlink || !before.Regular) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, cp)
		}
		homeOwned := existingManifest.OwnedByHome[cp]
		var homeRemoved []string
		for _, oldID := range homeOwned {
			if !enabledSet[oldID] {
				homeRemoved = append(homeRemoved, oldID)
			}
		}
		after, err := MergeClaudeJSON(before.Data, servers, homeOwned, homeRemoved)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %s: %w", u.ID(), cp, err)
		}
		claudeHomes = append(claudeHomes, homePlan{path: cp, before: before, after: after})
		changes = append(changes, fileChange(cp, before, after))
	}

	claudeSettings := make([]homePlan, 0, len(claudeSettingsPaths))
	for _, sp := range claudeSettingsPaths {
		before, err := u.host.ReadFile(ctx, sp)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if before.Exists && (before.Symlink || !before.Regular) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, sp)
		}
		after, err := MergeClaudeSettingsJSON(before.Data, cfg.AllowChatConnectors)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %s: %w", u.ID(), sp, err)
		}
		claudeSettings = append(claudeSettings, homePlan{path: sp, before: before, after: after})
		changes = append(changes, fileChange(sp, before, after))
	}

	codexBlock := RenderCodexManagedBlock(servers)
	codexHomes := make([]homePlan, 0, len(codexPaths))
	for _, xp := range codexPaths {
		before, err := u.host.ReadFile(ctx, xp)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if before.Exists && (before.Symlink || !before.Regular) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, xp)
		}
		if before.Exists {
			if err := CheckCodexCollisions(string(before.Data), servers); err != nil {
				return contract.Plan{}, fmt.Errorf("plan %s: %s: %w", u.ID(), xp, err)
			}
		}
		afterStr, err := ApplyManagedBlock(string(before.Data), codexBlock)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %s: %w", u.ID(), xp, err)
		}
		after := []byte(afterStr)
		if err := ValidateCodexTOML(after); err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %s: %w", u.ID(), xp, err)
		}
		codexHomes = append(codexHomes, homePlan{path: xp, before: before, after: after})
		changes = append(changes, fileChange(xp, before, after))
	}

	b := planBundle{
		cfg:            cfg,
		servers:        servers,
		manifestPath:   manifestPath,
		manifestBefore: manifestBefore,
		manifestAfter:  manifestAfter,
		claudeHomes:    claudeHomes,
		claudeSettings: claudeSettings,
		codexHomes:     codexHomes,
		codexBlock:     codexBlock,
		blockers:       slices.Clone(blockers),
		changes:        slices.Clone(changes),
	}
	planID, planDigest := computePlanID(b)
	u.cachePlan(planID, b)

	return contract.Plan{
		ID:          planID,
		Unit:        u.ID(),
		Digest:      planDigest,
		Changes:     changes,
		NonDefaults: nonDefaults,
		BlockedBy:   blockers,
		CannotUndo:  []string{},
	}, nil
}

// Apply updates the manifest and every agent config home atomically via tx,
// and emits per-home sign-in hand-overs for servers requiring interactive auth.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() || !slices.Equal(p.Changes, b.changes) {
		return fmt.Errorf("apply %s: %w: plan does not match approved change set", u.ID(), ErrPlanDrifted)
	}
	if len(b.blockers) > 0 {
		return fmt.Errorf("apply %s: %w: %s", u.ID(), ErrPlanBlocked, strings.Join(b.blockers, "; "))
	}

	if err := verifyPreApplyState(ctx, u.host, b.manifestPath, b.manifestBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	for _, ch := range b.claudeHomes {
		if err := verifyPreApplyState(ctx, u.host, ch.path, ch.before); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}
	for _, cs := range b.claudeSettings {
		if err := verifyPreApplyState(ctx, u.host, cs.path, cs.before); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}
	for _, xh := range b.codexHomes {
		if err := verifyPreApplyState(ctx, u.host, xh.path, xh.before); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}

	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}
	if !b.manifestBefore.Exists || !bytes.Equal(b.manifestBefore.Data, b.manifestAfter) {
		if err := tx.WriteFile(ctx, b.manifestPath, b.manifestAfter, filePerm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.manifestPath, err)
		}
	}
	for _, ch := range b.claudeHomes {
		if !ch.before.Exists || !bytes.Equal(ch.before.Data, ch.after) {
			perm := filePerm
			if ch.before.Exists {
				perm = ch.before.Mode & fullModeMask
			}
			if err := tx.WriteFile(ctx, ch.path, ch.after, perm, owner); err != nil {
				return fmt.Errorf("apply %s: write %s: %w", u.ID(), ch.path, err)
			}
		}
	}
	for _, cs := range b.claudeSettings {
		if !cs.before.Exists || !bytes.Equal(cs.before.Data, cs.after) {
			perm := filePerm
			if cs.before.Exists {
				perm = cs.before.Mode & fullModeMask
			}
			if err := tx.WriteFile(ctx, cs.path, cs.after, perm, owner); err != nil {
				return fmt.Errorf("apply %s: write %s: %w", u.ID(), cs.path, err)
			}
		}
	}
	for _, xh := range b.codexHomes {
		if !xh.before.Exists {
			if err := tx.WriteFile(ctx, xh.path, xh.after, filePerm, owner); err != nil {
				return fmt.Errorf("apply %s: write %s: %w", u.ID(), xh.path, err)
			}
		} else if !bytes.Equal(xh.before.Data, xh.after) {
			if err := tx.EnsureBlock(ctx, xh.path, b.codexBlock); err != nil {
				return fmt.Errorf("apply %s: ensure block %s: %w", u.ID(), xh.path, err)
			}
		}
	}

	// Emit per-home sign-in hand-overs for every server requiring interactive auth.
	for _, srv := range b.servers {
		if !srv.RequiresSignIn {
			continue
		}
		note := srv.SignInNote
		if note == "" {
			note = fmt.Sprintf("Complete interactive sign-in for MCP server %q.", srv.ID)
		}
		for _, ch := range b.claudeHomes {
			tx.Emit(contract.Event{
				Unit: u.ID(),
				Kind: contract.EventHandover,
				Text: fmt.Sprintf("[%s] %s", ch.path, note),
			})
		}
		for _, xh := range b.codexHomes {
			tx.Emit(contract.Event{
				Unit: u.ID(),
				Kind: contract.EventHandover,
				Text: fmt.Sprintf("[%s] %s", xh.path, note),
			})
		}
	}
	return nil
}

// Verify checks the manifest and parses complete rendered JSON/TOML across
// every configured Claude and Codex profile home (including AC-2
// disableClaudeAiConnectors).
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var manifestIssues, claudeIssues, claudeSettingsIssues, codexIssues []string
	if st, err := u.host.ReadFile(ctx, b.manifestPath); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	} else if !st.Exists || st.Symlink || !st.Regular || !bytes.Equal(st.Data, b.manifestAfter) {
		manifestIssues = append(manifestIssues, b.manifestPath+" missing or differs from plan")
	}

	for _, ch := range b.claudeHomes {
		st, err := u.host.ReadFile(ctx, ch.path)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		if !st.Exists || st.Symlink || !st.Regular || !bytes.Equal(st.Data, ch.after) {
			claudeIssues = append(claudeIssues, ch.path+" missing or differs from plan")
			continue
		}
		if err := ValidateClaudeJSON(st.Data); err != nil {
			claudeIssues = append(claudeIssues, ch.path+": "+err.Error())
		}
	}

	for _, cs := range b.claudeSettings {
		st, err := u.host.ReadFile(ctx, cs.path)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		if !st.Exists || st.Symlink || !st.Regular || !bytes.Equal(st.Data, cs.after) {
			claudeSettingsIssues = append(claudeSettingsIssues, cs.path+" missing or differs from plan")
			continue
		}
		if err := ValidateClaudeSettingsJSON(st.Data, !b.cfg.AllowChatConnectors); err != nil {
			claudeSettingsIssues = append(claudeSettingsIssues, cs.path+": "+err.Error())
		}
	}

	for _, xh := range b.codexHomes {
		st, err := u.host.ReadFile(ctx, xh.path)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		if !st.Exists || st.Symlink || !st.Regular {
			codexIssues = append(codexIssues, xh.path+" missing or not a regular file")
			continue
		}
		if err := ValidateCodexTOML(st.Data); err != nil {
			codexIssues = append(codexIssues, xh.path+": "+err.Error())
		}
		body, found, err := ExtractManagedBlock(string(st.Data))
		switch {
		case err != nil:
			codexIssues = append(codexIssues, xh.path+": "+err.Error())
		case !found:
			codexIssues = append(codexIssues, xh.path+" missing managed block "+string(BlockID))
		case body != b.codexBlock.Body:
			codexIssues = append(codexIssues, xh.path+" managed block differs from plan")
		}
	}

	checks := []contract.CheckResult{
		{Name: CheckManifest, OK: len(manifestIssues) == 0, Detail: detailOrOK(manifestIssues)},
		{Name: CheckClaudeJSON, OK: len(claudeIssues) == 0, Detail: detailOrOK(claudeIssues)},
		{Name: CheckClaudeSettings, OK: len(claudeSettingsIssues) == 0, Detail: detailOrOK(claudeSettingsIssues)},
		{Name: CheckCodexTOML, OK: len(codexIssues) == 0, Detail: detailOrOK(codexIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(manifestIssues) > 0 || len(claudeIssues) > 0 || len(claudeSettingsIssues) > 0 || len(codexIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates post-apply drift and all required backups BEFORE
// mutating anything, then restores/removes every agent config home with
// recorded mode and owner. Retry-safe and idempotent across every boundary (AC-3).
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	defaultOwner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}
	reader, _ := tx.(BackupReader)
	metaReader, _ := tx.(BackupMetaReader)
	preloaded := make(map[contract.BackupRef][]byte, len(r.Changes))
	preloadedMeta := make(map[contract.BackupRef]FileMetadata, len(r.Changes))
	alreadyDone := make([]bool, len(r.Changes))

	for i, ch := range r.Changes {
		switch ch.Action {
		case contract.ActionCreate:
			cur, err := u.host.ReadFile(ctx, ch.Target)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.Exists {
				alreadyDone[i] = true
				continue
			}
			if cur.Symlink || !cur.Regular || (ch.After != "" && digestBytes(cur.Data) != ch.After) {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
		case contract.ActionReplace:
			if reader == nil {
				return fmt.Errorf("revert %s: %w: no backup reader for %s", u.ID(), ErrBackupMissing, ch.Target)
			}
			orig, ok := reader.Backup(ch.Backup)
			if !ok {
				return fmt.Errorf("revert %s: %w: backup %s for %s", u.ID(), ErrBackupMissing, ch.Backup, ch.Target)
			}
			if ch.Before != "" && digestBytes(orig) != ch.Before {
				return fmt.Errorf("revert %s: %w: backup %s for %s does not match receipt before digest", u.ID(), ErrChecksumMismatch, ch.Backup, ch.Target)
			}
			preloaded[ch.Backup] = orig
			if metaReader != nil {
				if meta, ok := metaReader.BackupMeta(ch.Backup); ok {
					preloadedMeta[ch.Backup] = meta
				}
			}

			cur, err := u.host.ReadFile(ctx, ch.Target)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.Exists || cur.Symlink || !cur.Regular {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if bytes.Equal(cur.Data, orig) {
				metaMatches := true
				if meta, hasMeta := preloadedMeta[ch.Backup]; hasMeta {
					if (cur.Mode & fullModeMask) != (meta.Mode & fullModeMask) {
						metaMatches = false
					}
					if cur.HasOwner && cur.Owner != meta.Owner {
						metaMatches = false
					}
				}
				if metaMatches {
					alreadyDone[i] = true
				}
				continue
			}
			if ch.After != "" && digestBytes(cur.Data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}

	for i := len(r.Changes) - 1; i >= 0; i-- {
		if alreadyDone[i] {
			continue
		}
		ch := r.Changes[i]
		switch ch.Action {
		case contract.ActionCreate:
			if err := tx.Remove(ctx, ch.Target); err != nil {
				return fmt.Errorf("revert %s: remove %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionReplace:
			perm := filePerm
			targetOwner := defaultOwner
			if meta, hasMeta := preloadedMeta[ch.Backup]; hasMeta {
				perm = meta.Mode & fullModeMask
				targetOwner = meta.Owner
			} else if cur, err := u.host.ReadFile(ctx, ch.Target); err == nil && cur.Exists && cur.Regular {
				perm = cur.Mode & fullModeMask
			}
			if err := tx.WriteFile(ctx, ch.Target, preloaded[ch.Backup], perm, targetOwner); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}
	return nil
}

func (u *Unit) cachePlan(id contract.PlanID, b planBundle) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, exists := u.plans[id]; !exists {
		if len(u.order) >= maxCachedPlans {
			delete(u.plans, u.order[0])
			u.order = u.order[1:]
		}
		u.order = append(u.order, id)
	}
	u.plans[id] = b
}

func (u *Unit) lookup(id contract.PlanID) (planBundle, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.plans[id]
	if !ok {
		return planBundle{}, fmt.Errorf("%w: %s", ErrPlanUnknown, id)
	}
	return b, nil
}

func fileChange(target string, before FileState, want []byte) contract.Change {
	after := digestBytes(want)
	if !before.Exists {
		return contract.Change{Target: target, Action: contract.ActionCreate, After: after, Risk: contract.RiskLow}
	}
	beforeDigest := digestBytes(before.Data)
	if beforeDigest == after {
		return contract.Change{Target: target, Action: contract.ActionNone, Before: beforeDigest, After: after, Risk: contract.RiskLow}
	}
	return contract.Change{Target: target, Action: contract.ActionReplace, Before: beforeDigest, After: after, Risk: contract.RiskLow}
}

func verifyPreApplyState(ctx context.Context, host Host, path string, planned FileState) error {
	cur, err := host.ReadFile(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || cur.Symlink != planned.Symlink || !bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

type homeDigestItem struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Before []byte `json:"before"`
	After  []byte `json:"after"`
}

type planDigestPayload struct {
	ManifestPath   string            `json:"manifest_path"`
	ManifestExists bool              `json:"manifest_exists"`
	ManifestBefore []byte            `json:"manifest_before"`
	ManifestAfter  []byte            `json:"manifest_after"`
	ClaudeHomes    []homeDigestItem  `json:"claude_homes"`
	ClaudeSettings []homeDigestItem  `json:"claude_settings"`
	CodexHomes     []homeDigestItem  `json:"codex_homes"`
	Blockers       []string          `json:"blockers"`
	Changes        []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	claudeItems := make([]homeDigestItem, len(b.claudeHomes))
	for i, ch := range b.claudeHomes {
		claudeItems[i] = homeDigestItem{Path: ch.path, Exists: ch.before.Exists, Before: ch.before.Data, After: ch.after}
	}
	claudeSettingsItems := make([]homeDigestItem, len(b.claudeSettings))
	for i, cs := range b.claudeSettings {
		claudeSettingsItems[i] = homeDigestItem{Path: cs.path, Exists: cs.before.Exists, Before: cs.before.Data, After: cs.after}
	}
	codexItems := make([]homeDigestItem, len(b.codexHomes))
	for i, xh := range b.codexHomes {
		codexItems[i] = homeDigestItem{Path: xh.path, Exists: xh.before.Exists, Before: xh.before.Data, After: xh.after}
	}
	payload := planDigestPayload{
		ManifestPath:   b.manifestPath,
		ManifestExists: b.manifestBefore.Exists,
		ManifestBefore: b.manifestBefore.Data,
		ManifestAfter:  b.manifestAfter,
		ClaudeHomes:    claudeItems,
		ClaudeSettings: claudeSettingsItems,
		CodexHomes:     codexItems,
		Blockers:       b.blockers,
		Changes:        b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("mcp-" + hexSum[:16]), contract.Digest(hexSum)
}

func digestBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func detailOrOK(issues []string) string {
	if len(issues) == 0 {
		return "ok"
	}
	return strings.Join(issues, "; ")
}
