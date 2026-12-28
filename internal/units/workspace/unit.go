package workspace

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
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Provider and state-key identifiers for workspace non-file state.
const (
	ProviderName   contract.StateProviderName = "workspace"
	StateKeyLayout contract.StateKey          = "workspace:layout"
)

// Check names reported by Verify.
const (
	CheckManifest = "workspace.manifest"
	CheckDirs     = "workspace.dirs"
	CheckRepos    = "workspace.repos"
)

const (
	filePerm       fs.FileMode = 0o600
	dirPerm        fs.FileMode = 0o700
	fullModeMask   fs.FileMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	maxCachedPlans int         = 32
)

func trustedGitPaths() [3]string {
	return [3]string{
		"/usr/bin/git",
		"/opt/homebrew/bin/git",
		"/usr/local/bin/git",
	}
}

// TombstonePath returns the deterministic sibling tombstone path used before
// os.RemoveAll deletes a kit-created repository, allowing interrupted reverts
// to sweep leftover tombstones cleanly on resume.
func TombstonePath(repoPath string) string {
	return filepath.Join(filepath.Dir(repoPath), ".wskit-removing-"+filepath.Base(repoPath))
}

// FileState summarises a filesystem entry inspected without following symlinks.
type FileState struct {
	Exists   bool
	Regular  bool
	IsDir    bool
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

// RepoState summarises the live state of a target repository path.
type RepoState struct {
	Exists      bool
	IsDir       bool
	Symlink     bool
	IsGitRepo   bool
	OriginURL   string
	Branch      string
	Dirty       bool
	CleanProven bool
	DirtyReason string
}

// Host abstracts filesystem and Git operations for the workspace unit.
type Host interface {
	ManifestPath() string
	DefaultRoot() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	ListDir(ctx context.Context, path string) ([]string, error)
	CheckNoSymlinkAncestors(ctx context.Context, path string) error
	EnsureDir(ctx context.Context, path string, perm fs.FileMode) error
	RemoveEmptyDir(ctx context.Context, path string) error
	InspectRepo(ctx context.Context, path string) (RepoState, error)
	CloneRepo(ctx context.Context, spec RepoSpec, destPath string) error
	RemoveRepo(ctx context.Context, path string) error
	SweepTombstone(ctx context.Context, repoPath string) error
}

// BackupReader is the unit-local optional backup-lookup interface matching the
// engine/contract backup reader shape without introducing an internal/engine
// import cycle.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// BackupMetaReader is the unit-local optional metadata-lookup interface
// matching the manifest-backed revert Tx shape without introducing an
// internal/engine import cycle.
type BackupMetaReader interface {
	BackupMeta(ref contract.BackupRef) (FileMetadata, bool)
}

// OSHost is the default Host backed by the local filesystem and trusted git.
type OSHost struct {
	manifestPath string
	defaultRoot  string
	gitPath      string
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithManifestPath overrides ~/.config/wskit/workspace.toml.
func WithManifestPath(p string) OSHostOption { return func(h *OSHost) { h.manifestPath = p } }

// WithDefaultRoot overrides the default ~/workspace root.
func WithDefaultRoot(p string) OSHostOption { return func(h *OSHost) { h.defaultRoot = p } }

// WithGitPath overrides the resolved git executable path (intended for tests).
func WithGitPath(p string) OSHostOption { return func(h *OSHost) { h.gitPath = p } }

// NewOSHost constructs an OSHost with default user-scope workspace paths.
func NewOSHost(opts ...OSHostOption) *OSHost {
	home, _ := os.UserHomeDir()
	h := &OSHost{
		manifestPath: filepath.Join(home, ".config", "wskit", "workspace.toml"),
		defaultRoot:  filepath.Join(home, "workspace"),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

// ManifestPath returns ~/.config/wskit/workspace.toml.
func (h *OSHost) ManifestPath() string { return h.manifestPath }

// DefaultRoot returns the default workspace root directory.
func (h *OSHost) DefaultRoot() string { return h.defaultRoot }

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
		IsDir:   info.IsDir(),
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
	data, err := os.ReadFile(path) //nolint:gosec // owned workspace manifest path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

// ListDir returns entry names inside directory path (nil if absent).
func (h *OSHost) ListDir(ctx context.Context, path string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("list dir %s: %w", path, err)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("readdir %s: %w", path, err)
	}
	names := make([]string, 0, len(entries))
	for _, en := range entries {
		names = append(names, en.Name())
	}
	return names, nil
}

// CheckNoSymlinkAncestors walks every existing path component from '/' down to
// path using Lstat and refuses any symlink.
func (h *OSHost) CheckNoSymlinkAncestors(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("check ancestors %s: %w", path, err)
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("%w: %s is not absolute", ErrInvalidConfig, path)
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), string(filepath.Separator))
	cur := "/"
	for _, part := range parts {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("lstat %s: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s is a symlink", ErrSymlinkRefused, cur)
		}
	}
	return nil
}

// EnsureDir creates path (and missing ancestors) after verifying no ancestor is
// a symlink.
func (h *OSHost) EnsureDir(ctx context.Context, path string, perm fs.FileMode) error {
	if err := h.CheckNoSymlinkAncestors(ctx, path); err != nil {
		return err
	}
	if err := os.MkdirAll(path, perm); err != nil {
		return fmt.Errorf("mkdir %s: %w", path, err)
	}
	return nil
}

// RemoveEmptyDir removes path only if it is an empty directory with no symlink ancestors.
func (h *OSHost) RemoveEmptyDir(ctx context.Context, path string) error {
	if err := h.CheckNoSymlinkAncestors(ctx, path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("lstat %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrSymlinkRefused, path)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrPlanDrifted, path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("rmdir %s: %w", path, err)
	}
	return nil
}

func (h *OSHost) resolveGit() (string, error) {
	if h.gitPath != "" {
		if !filepath.IsAbs(h.gitPath) {
			return "", fmt.Errorf("%w: git path %q must be absolute", ErrInvalidConfig, h.gitPath)
		}
		return h.gitPath, nil
	}
	for _, candidate := range trustedGitPaths() {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: trusted git executable not found", ErrInvalidConfig)
}

// BuildGitEnv constructs the isolated environment for git invocations,
// forwarding HOME and SSH_AUTH_SOCK when set and enforcing non-interactive SSH
// via GIT_SSH_COMMAND="ssh -o BatchMode=yes".
func BuildGitEnv(lookup func(string) (string, bool)) []string {
	env := []string{
		"PATH=/usr/bin:/bin",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_SSH_COMMAND=ssh -o BatchMode=yes",
		"LC_ALL=C",
	}
	if lookup != nil {
		for _, key := range []string{"HOME", "SSH_AUTH_SOCK"} {
			if val, ok := lookup(key); ok && val != "" {
				env = append(env, key+"="+val)
			}
		}
	}
	return env
}

func (h *OSHost) runGit(ctx context.Context, args ...string) (string, error) {
	gitBin, err := h.resolveGit()
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, gitBin, args...) //nolint:gosec // trusted absolute git binary
	cmd.Env = BuildGitEnv(os.LookupEnv)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %v: %w (%s)", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// InspectRepo checks the live repository state at path without following symlinks.
func (h *OSHost) InspectRepo(ctx context.Context, path string) (RepoState, error) {
	if err := ctx.Err(); err != nil {
		return RepoState{}, fmt.Errorf("inspect repo %s: %w", path, err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RepoState{Exists: false}, nil
		}
		return RepoState{}, fmt.Errorf("lstat %s: %w", path, err)
	}
	st := RepoState{
		Exists:  true,
		IsDir:   info.IsDir(),
		Symlink: info.Mode()&os.ModeSymlink != 0,
	}
	if st.Symlink || !st.IsDir {
		return st, nil
	}
	if _, err := os.Lstat(filepath.Join(path, ".git")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		return RepoState{}, fmt.Errorf("lstat %s/.git: %w", path, err)
	}
	st.IsGitRepo = true
	if origin, err := h.runGit(ctx, "-C", path, "remote", "get-url", "origin"); err == nil {
		st.OriginURL = origin
	}
	if branch, err := h.runGit(ctx, "-C", path, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
		st.Branch = branch
	}
	// Fail-closed cleanliness proof: working tree + ignored files, stashes,
	// attached HEAD, unpushed commits/tags, and single-worktree checks must all
	// exit 0 and pass before Revert or Restore may delete a repository.
	porcelain, err := h.runGit(ctx, "-C", path, "status", "--porcelain", "--ignored")
	if err != nil {
		st.Dirty = true
		st.DirtyReason = "git status failed: " + err.Error()
		return st, nil
	}
	if strings.TrimSpace(porcelain) != "" {
		st.Dirty = true
		st.DirtyReason = "uncommitted, untracked, or ignored files present"
		return st, nil
	}
	stashes, err := h.runGit(ctx, "-C", path, "stash", "list")
	if err != nil {
		st.Dirty = true
		st.DirtyReason = "git stash list failed: " + err.Error()
		return st, nil
	}
	if strings.TrimSpace(stashes) != "" {
		st.Dirty = true
		st.DirtyReason = "git stashes present"
		return st, nil
	}
	if _, err := h.runGit(ctx, "-C", path, "symbolic-ref", "-q", "HEAD"); err != nil {
		st.Dirty = true
		st.DirtyReason = "detached HEAD or unreadable symbolic ref"
		return st, nil
	}
	unpushed, err := h.runGit(ctx, "-C", path, "rev-list", "HEAD", "--branches", "--tags", "--not", "--remotes")
	if err != nil {
		st.Dirty = true
		st.DirtyReason = "git rev-list failed: " + err.Error()
		return st, nil
	}
	if strings.TrimSpace(unpushed) != "" {
		st.Dirty = true
		st.DirtyReason = "unpushed local commits or tags present"
		return st, nil
	}
	wtOut, err := h.runGit(ctx, "-C", path, "worktree", "list", "--porcelain")
	if err != nil {
		st.Dirty = true
		st.DirtyReason = "git worktree list failed: " + err.Error()
		return st, nil
	}
	worktreeCount := 0
	for _, line := range strings.Split(wtOut, "\n") {
		if strings.HasPrefix(line, "worktree ") {
			worktreeCount++
		}
	}
	if worktreeCount == 0 {
		st.Dirty = true
		st.DirtyReason = "git worktree list returned no worktrees"
		return st, nil
	}
	if worktreeCount > 1 {
		st.Dirty = true
		st.DirtyReason = "linked git worktrees present"
		return st, nil
	}
	st.CleanProven = true
	return st, nil
}

// CloneRepo clones spec into destPath using trusted git with flag-injection guards.
func (h *OSHost) CloneRepo(ctx context.Context, spec RepoSpec, destPath string) error {
	if err := h.CheckNoSymlinkAncestors(ctx, destPath); err != nil {
		return err
	}
	args := []string{"clone"}
	if spec.Branch != "" {
		args = append(args, "--branch", spec.Branch, "--single-branch")
	}
	args = append(args, "--", spec.URL, destPath)
	if _, err := h.runGit(ctx, args...); err != nil {
		return fmt.Errorf("clone %s: %w", spec.Name, err)
	}
	return nil
}

// RemoveRepo deletes a kit-cloned Git checkout by first renaming it to a
// deterministic sibling tombstone and then removing the tombstone.
func (h *OSHost) RemoveRepo(ctx context.Context, path string) error {
	if err := h.CheckNoSymlinkAncestors(ctx, path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return h.SweepTombstone(ctx, path)
		}
		return fmt.Errorf("lstat %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrSymlinkRefused, path)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrPlanDrifted, path)
	}
	if _, err := os.Lstat(filepath.Join(path, ".git")); err != nil {
		return fmt.Errorf("%w: %s is not a git repository", ErrPlanDrifted, path)
	}
	tomb := TombstonePath(path)
	if err := h.SweepTombstone(ctx, path); err != nil {
		return err
	}
	if err := os.Rename(path, tomb); err != nil {
		return fmt.Errorf("tombstone rename %s -> %s: %w", path, tomb, err)
	}
	if err := os.RemoveAll(tomb); err != nil {
		return fmt.Errorf("remove tombstone %s: %w", tomb, err)
	}
	return nil
}

// SweepTombstone removes any leftover sibling tombstone left behind by an
// interrupted RemoveRepo after rename and before RemoveAll completed.
func (h *OSHost) SweepTombstone(ctx context.Context, repoPath string) error {
	tomb := TombstonePath(repoPath)
	if err := h.CheckNoSymlinkAncestors(ctx, tomb); err != nil {
		return err
	}
	info, err := os.Lstat(tomb)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("lstat tombstone %s: %w", tomb, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: tombstone %s", ErrSymlinkRefused, tomb)
	}
	if err := os.RemoveAll(tomb); err != nil {
		return fmt.Errorf("sweep tombstone %s: %w", tomb, err)
	}
	return nil
}

// stateSnapshot is the canonical JSON representation exchanged with engine.Tx.SetState.
type stateSnapshot struct {
	Dirs  map[string]bool      `json:"dirs"`
	Repos map[string]repoEntry `json:"repos"`
}

type repoEntry struct {
	Exists    bool   `json:"exists"`
	OriginURL string `json:"origin_url,omitempty"`
	Branch    string `json:"branch,omitempty"`
}

type layoutWritePayload struct {
	CreateDirs []string      `json:"create_dirs,omitempty"`
	CloneRepos []repoCloneOp `json:"clone_repos,omitempty"`
}

type repoCloneOp struct {
	Spec     RepoSpec `json:"spec"`
	DestPath string   `json:"dest_path"`
}

// StateProvider implements contract.StateProvider for workspace directories and
// cloned repositories so engine.Engine can snapshot and roll back non-file state.
type StateProvider struct {
	host  Host
	mu    sync.Mutex
	dirs  []string
	repos []string
}

var _ contract.StateProvider = (*StateProvider)(nil)

// NewStateProvider creates a workspace StateProvider backed by host.
func NewStateProvider(host Host) *StateProvider {
	return &StateProvider{host: host}
}

// Name returns ProviderName.
func (p *StateProvider) Name() contract.StateProviderName { return ProviderName }

// Track records the workspace directories and repository paths included in
// Snapshot and Restore.
func (p *StateProvider) Track(dirs, repos []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	dirSet := make(map[string]bool, len(p.dirs)+len(dirs))
	for _, d := range p.dirs {
		dirSet[d] = true
	}
	for _, d := range dirs {
		dirSet[d] = true
	}
	mergedDirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		mergedDirs = append(mergedDirs, d)
	}
	slices.Sort(mergedDirs)
	p.dirs = mergedDirs

	repoSet := make(map[string]bool, len(p.repos)+len(repos))
	for _, r := range p.repos {
		repoSet[r] = true
	}
	for _, r := range repos {
		repoSet[r] = true
	}
	mergedRepos := make([]string, 0, len(repoSet))
	for r := range repoSet {
		mergedRepos = append(mergedRepos, r)
	}
	slices.Sort(mergedRepos)
	p.repos = mergedRepos
}

// Read returns the current JSON-encoded state for key.
func (p *StateProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if key != StateKeyLayout {
		return contract.State{}, fmt.Errorf("%w: unknown workspace state key %q", ErrInvalidConfig, key)
	}
	snap, err := p.Snapshot(ctx)
	if err != nil {
		return contract.State{}, err
	}
	return contract.State{Value: string(snap.Data)}, nil
}

// Snapshot inspects all tracked directories and repositories and returns a
// canonical JSON state snapshot.
func (p *StateProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	p.mu.Lock()
	dirs := slices.Clone(p.dirs)
	repos := slices.Clone(p.repos)
	p.mu.Unlock()

	snap := stateSnapshot{
		Dirs:  make(map[string]bool, len(dirs)),
		Repos: make(map[string]repoEntry, len(repos)),
	}
	for _, d := range dirs {
		st, err := p.host.ReadFile(ctx, d)
		if err != nil {
			return contract.Snapshot{}, fmt.Errorf("snapshot dir %s: %w", d, err)
		}
		snap.Dirs[d] = st.Exists && st.IsDir && !st.Symlink
	}
	for _, r := range repos {
		rs, err := p.host.InspectRepo(ctx, r)
		if err != nil {
			return contract.Snapshot{}, fmt.Errorf("snapshot repo %s: %w", r, err)
		}
		snap.Repos[r] = repoEntry{
			Exists:    rs.Exists && rs.IsGitRepo && !rs.Symlink,
			OriginURL: rs.OriginURL,
			Branch:    rs.Branch,
		}
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal workspace snapshot: %w", err)
	}
	return contract.Snapshot{Provider: ProviderName, Data: raw}, nil
}

// Write applies StateKeyLayout mutations (creating missing directories and
// cloning missing repositories under one pre-mutation snapshot).
func (p *StateProvider) Write(ctx context.Context, key contract.StateKey, desired contract.State) error {
	if key != StateKeyLayout {
		return fmt.Errorf("%w: unknown workspace state key %q", ErrInvalidConfig, key)
	}
	var payload layoutWritePayload
	if err := json.Unmarshal([]byte(desired.Value), &payload); err != nil {
		return fmt.Errorf("%w: decode layout payload: %w", ErrInvalidConfig, err)
	}
	repoPaths := make([]string, 0, len(payload.CloneRepos))
	for _, op := range payload.CloneRepos {
		repoPaths = append(repoPaths, op.DestPath)
	}
	p.Track(payload.CreateDirs, repoPaths)
	for _, d := range payload.CreateDirs {
		if err := p.host.EnsureDir(ctx, d, dirPerm); err != nil {
			return fmt.Errorf("ensure dir %s: %w", d, err)
		}
	}
	for _, op := range payload.CloneRepos {
		if err := p.host.CloneRepo(ctx, op.Spec, op.DestPath); err != nil {
			return fmt.Errorf("clone %s: %w", op.DestPath, err)
		}
	}
	return nil
}

// RestoresOnlyItsOwnWork tells the engine to roll the layout back as a whole
// with Restore. The value that Write takes is an instruction and never the
// value that Read returns.
func (p *StateProvider) RestoresOnlyItsOwnWork() {}

// Restore removes only repositories and empty directories that did not exist in
// snap. Dirty repositories fail closed with ErrRepoDirty before deletion.
func (p *StateProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	var snap stateSnapshot
	if err := json.Unmarshal(s.Data, &snap); err != nil {
		return fmt.Errorf("decode workspace snapshot: %w", err)
	}
	snapDirs := make([]string, 0, len(snap.Dirs))
	for dp := range snap.Dirs {
		snapDirs = append(snapDirs, dp)
	}
	snapRepos := make([]string, 0, len(snap.Repos))
	for rp := range snap.Repos {
		snapRepos = append(snapRepos, rp)
	}
	p.Track(snapDirs, snapRepos)
	var reposToRemove []string
	var reposToSweep []string
	for rp, entry := range snap.Repos {
		if entry.Exists {
			continue
		}
		if err := p.host.CheckNoSymlinkAncestors(ctx, rp); err != nil {
			return fmt.Errorf("check %s for restore: %w", rp, err)
		}
		rs, err := p.host.InspectRepo(ctx, rp)
		if err != nil {
			return fmt.Errorf("inspect %s for restore: %w", rp, err)
		}
		if !rs.Exists {
			reposToSweep = append(reposToSweep, rp)
			continue
		}
		if rs.Dirty || !rs.CleanProven {
			return fmt.Errorf("%w: %s (%s)", ErrRepoDirty, rp, rs.DirtyReason)
		}
		reposToRemove = append(reposToRemove, rp)
	}
	for _, rp := range reposToSweep {
		if err := p.host.SweepTombstone(ctx, rp); err != nil {
			return fmt.Errorf("sweep tombstone %s: %w", rp, err)
		}
	}
	slices.Sort(reposToRemove)
	for i := len(reposToRemove) - 1; i >= 0; i-- {
		if err := p.host.RemoveRepo(ctx, reposToRemove[i]); err != nil {
			return fmt.Errorf("remove repo %s: %w", reposToRemove[i], err)
		}
	}

	var dirsToRemove []string
	for dp, existed := range snap.Dirs {
		if !existed {
			if err := p.host.CheckNoSymlinkAncestors(ctx, dp); err != nil {
				return fmt.Errorf("check %s for restore: %w", dp, err)
			}
			dirsToRemove = append(dirsToRemove, dp)
		}
	}
	// Remove deepest directories first so child dirs are emptied before parents.
	slices.SortFunc(dirsToRemove, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(b, a)
	})
	for _, dp := range dirsToRemove {
		if err := p.host.RemoveEmptyDir(ctx, dp); err != nil {
			return fmt.Errorf("remove dir %s: %w", dp, err)
		}
	}
	return nil
}

type repoPlan struct {
	spec     RepoSpec
	destPath string
	before   RepoState
	clone    bool
}

type planBundle struct {
	cfg            Config
	manifestPath   string
	manifestBefore FileState
	manifestAfter  []byte
	allDirs        []string
	createDirs     []string
	repos          []repoPlan
	blockers       []string
	changes        []contract.Change
}

// Unit implements contract.Unit for contract.UnitWorkspace (EPC-021).
type Unit struct {
	host     Host
	provider *StateProvider
	mu       sync.Mutex
	plans    map[contract.PlanID]planBundle
	order    []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a workspace Unit backed by host and an optional StateProvider
// (if nil, a new StateProvider bound to host is created).
func New(host Host, provider ...*StateProvider) *Unit {
	var prov *StateProvider
	if len(provider) > 0 && provider[0] != nil {
		prov = provider[0]
	} else {
		prov = NewStateProvider(host)
	}
	return &Unit{
		host:     host,
		provider: prov,
		plans:    make(map[contract.PlanID]planBundle),
	}
}

// Provider returns the unit's StateProvider for registration in engine.Options.
func (u *Unit) Provider() *StateProvider { return u.provider }

// ID returns contract.UnitWorkspace.
func (u *Unit) ID() contract.UnitID { return contract.UnitWorkspace }

// Describe returns static metadata, owned manifest path, and state keys.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeUser,
		DependsOn:      []contract.UnitID{contract.UnitTools, contract.UnitGitIdentity},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.host.ManifestPath()},
		OwnedStateKeys: []contract.StateKey{StateKeyLayout},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports whether the managed workspace manifest exists on the host.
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

// Plan validates workspace layout and repositories, checks for symlinks and
// remote-URL mismatches, and previews directory, clone, and manifest changes.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	cfg, nonDefaults, err := ParseConfig(u.host.DefaultRoot(), in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}

	manifestPath := u.host.ManifestPath()
	blockers := []string{}
	manifestDir := filepath.Dir(manifestPath)
	dirSt, err := u.host.ReadFile(ctx, manifestDir)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if !dirSt.Exists {
		blockers = append(blockers, manifestDir+" directory does not exist")
	} else if dirSt.Symlink || !dirSt.IsDir {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a directory", u.ID(), ErrInvalidConfig, manifestDir)
	}

	manifestBefore, err := u.host.ReadFile(ctx, manifestPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if manifestBefore.Exists && (manifestBefore.Symlink || !manifestBefore.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, manifestPath)
	}
	prevManifest, err := ParseManifest(manifestBefore.Data)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	prevRepoCreated := make(map[string]bool, len(prevManifest.Repos))
	for _, pr := range prevManifest.Repos {
		if pr.CreatedByKit {
			prevRepoCreated[pr.Path] = true
		}
	}

	// Collect all required directories (root, subdirs, and repo parent dirs under root).
	dirSet := map[string]bool{cfg.Root: true}
	for _, sub := range cfg.Subdirs {
		addDirsUpTo(dirSet, cfg.Root, filepath.Join(cfg.Root, sub))
	}
	for _, repo := range cfg.Repos {
		repoParent := filepath.Dir(filepath.Join(cfg.Root, repo.Path))
		addDirsUpTo(dirSet, cfg.Root, repoParent)
	}
	allDirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		allDirs = append(allDirs, d)
	}
	slices.SortFunc(allDirs, func(a, b string) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	})

	var createDirs []string
	for _, d := range allDirs {
		if err := u.host.CheckNoSymlinkAncestors(ctx, d); err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		st, err := u.host.ReadFile(ctx, d)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if !st.Exists {
			createDirs = append(createDirs, d)
		} else if st.Symlink {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s", u.ID(), ErrSymlinkRefused, d)
		} else if !st.IsDir {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s exists and is not a directory", u.ID(), ErrInvalidConfig, d)
		}
	}

	repoPlans := make([]repoPlan, 0, len(cfg.Repos))
	manifestRepos := make([]ManagedRepoRecord, 0, len(cfg.Repos))
	for _, spec := range cfg.Repos {
		dest := filepath.Join(cfg.Root, spec.Path)
		if err := u.host.CheckNoSymlinkAncestors(ctx, dest); err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		rs, err := u.host.InspectRepo(ctx, dest)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if rs.Symlink {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s", u.ID(), ErrSymlinkRefused, dest)
		}
		if rs.Exists {
			if !rs.IsDir || !rs.IsGitRepo {
				return contract.Plan{}, fmt.Errorf("plan %s: %w: %s exists and is not a git repository", u.ID(), ErrInvalidConfig, dest)
			}
			if rs.OriginURL != spec.URL {
				return contract.Plan{}, fmt.Errorf("plan %s: %w: %s has origin %q, want %q", u.ID(), ErrRepoMismatch, dest, rs.OriginURL, spec.URL)
			}
			if spec.Branch != "" && rs.Branch != spec.Branch {
				return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is on branch %q, want %q", u.ID(), ErrRepoMismatch, dest, rs.Branch, spec.Branch)
			}
			repoPlans = append(repoPlans, repoPlan{spec: spec, destPath: dest, before: rs, clone: false})
			manifestRepos = append(manifestRepos, ManagedRepoRecord{
				Name:         spec.Name,
				Path:         dest,
				URL:          spec.URL,
				Branch:       spec.Branch,
				CreatedByKit: prevRepoCreated[dest],
			})
		} else {
			repoPlans = append(repoPlans, repoPlan{spec: spec, destPath: dest, before: rs, clone: true})
			manifestRepos = append(manifestRepos, ManagedRepoRecord{
				Name:         spec.Name,
				Path:         dest,
				URL:          spec.URL,
				Branch:       spec.Branch,
				CreatedByKit: true,
			})
		}
	}

	createdDirSet := make(map[string]bool, len(prevManifest.CreatedDirs)+len(createDirs))
	for _, d := range prevManifest.CreatedDirs {
		createdDirSet[d] = true
	}
	for _, d := range createDirs {
		createdDirSet[d] = true
	}
	mergedCreatedDirs := make([]string, 0, len(createdDirSet))
	for d := range createdDirSet {
		mergedCreatedDirs = append(mergedCreatedDirs, d)
	}
	slices.Sort(mergedCreatedDirs)

	manifestAfter := RenderManifest(Manifest{
		SchemaVersion: manifestSchemaVersion,
		Root:          cfg.Root,
		CreatedDirs:   mergedCreatedDirs,
		Repos:         manifestRepos,
	})

	var cloneOps []repoCloneOp
	for _, rp := range repoPlans {
		if rp.clone {
			cloneOps = append(cloneOps, repoCloneOp{Spec: rp.spec, DestPath: rp.destPath})
		}
	}
	changes := make([]contract.Change, 0, 2)
	if len(createDirs) > 0 || len(cloneOps) > 0 {
		rawLayout, _ := json.Marshal(layoutWritePayload{CreateDirs: createDirs, CloneRepos: cloneOps})
		changes = append(changes, contract.Change{
			Target: string(StateKeyLayout),
			Action: contract.ActionSet,
			After:  digestBytes(rawLayout),
			Risk:   contract.RiskLow,
		})
	}
	changes = append(changes, fileChange(manifestPath, manifestBefore, manifestAfter))

	b := planBundle{
		cfg:            cfg,
		manifestPath:   manifestPath,
		manifestBefore: manifestBefore,
		manifestAfter:  manifestAfter,
		allDirs:        allDirs,
		createDirs:     createDirs,
		repos:          repoPlans,
		blockers:       slices.Clone(blockers),
		changes:        slices.Clone(changes),
	}
	planRepos := make([]string, 0, len(repoPlans))
	for _, rp := range repoPlans {
		planRepos = append(planRepos, rp.destPath)
	}
	u.provider.Track(allDirs, planRepos)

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

// Apply creates missing directories, clones missing repositories via SetState,
// and writes ~/.config/wskit/workspace.toml.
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

	if err := verifyPreApplyFile(ctx, u.host, b.manifestPath, b.manifestBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	for _, d := range b.createDirs {
		st, err := u.host.ReadFile(ctx, d)
		if err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		if st.Exists {
			return fmt.Errorf("apply %s: %w: %s appeared since plan", u.ID(), ErrPlanDrifted, d)
		}
	}
	var cloneOps []repoCloneOp
	var trackRepos []string
	for _, rp := range b.repos {
		trackRepos = append(trackRepos, rp.destPath)
		rs, err := u.host.InspectRepo(ctx, rp.destPath)
		if err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		if rs.Exists != rp.before.Exists || rs.OriginURL != rp.before.OriginURL || rs.Branch != rp.before.Branch {
			return fmt.Errorf("apply %s: %w: %s changed since plan", u.ID(), ErrPlanDrifted, rp.destPath)
		}
		if rp.clone {
			cloneOps = append(cloneOps, repoCloneOp{Spec: rp.spec, DestPath: rp.destPath})
		}
	}

	// Track all directories and repos in the provider BEFORE calling SetState
	// so the engine's pre-write Snapshot covers every target.
	u.provider.Track(b.allDirs, trackRepos)

	if len(b.createDirs) > 0 || len(cloneOps) > 0 {
		rawLayout, err := json.Marshal(layoutWritePayload{CreateDirs: b.createDirs, CloneRepos: cloneOps})
		if err != nil {
			return fmt.Errorf("apply %s: encode layout: %w", u.ID(), err)
		}
		if err := tx.SetState(ctx, u.provider, StateKeyLayout, contract.State{Value: string(rawLayout)}); err != nil {
			return fmt.Errorf("apply %s: apply layout: %w", u.ID(), err)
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
	return nil
}

// Verify checks the manifest, all workspace directories, and every configured
// repository's origin URL and branch.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var manifestIssues, dirIssues, repoIssues []string
	if st, err := u.host.ReadFile(ctx, b.manifestPath); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	} else if !st.Exists || st.Symlink || !st.Regular || !bytes.Equal(st.Data, b.manifestAfter) {
		manifestIssues = append(manifestIssues, b.manifestPath+" missing or differs from plan")
	}

	for _, d := range b.allDirs {
		st, err := u.host.ReadFile(ctx, d)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		if !st.Exists || st.Symlink || !st.IsDir {
			dirIssues = append(dirIssues, d+" missing or not a directory")
		}
	}

	for _, rp := range b.repos {
		rs, err := u.host.InspectRepo(ctx, rp.destPath)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		switch {
		case !rs.Exists || rs.Symlink || !rs.IsGitRepo:
			repoIssues = append(repoIssues, rp.destPath+" missing or not a git repository")
		case rs.OriginURL != rp.spec.URL:
			repoIssues = append(repoIssues, fmt.Sprintf("%s origin=%q want %q", rp.destPath, rs.OriginURL, rp.spec.URL))
		case rp.spec.Branch != "" && rs.Branch != rp.spec.Branch:
			repoIssues = append(repoIssues, fmt.Sprintf("%s branch=%q want %q", rp.destPath, rs.Branch, rp.spec.Branch))
		}
	}

	checks := []contract.CheckResult{
		{Name: CheckManifest, OK: len(manifestIssues) == 0, Detail: detailOrOK(manifestIssues)},
		{Name: CheckDirs, OK: len(dirIssues) == 0, Detail: detailOrOK(dirIssues)},
		{Name: CheckRepos, OK: len(repoIssues) == 0, Detail: detailOrOK(repoIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(manifestIssues) > 0 || len(dirIssues) > 0 || len(repoIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates manifest backups/drift and verifies every kit-created
// repository is clean BEFORE mutating anything. It removes kit-created repos
// first, then kit-created empty directories deepest-first, and restores/removes
// the manifest last so an interrupted revert always resumes cleanly.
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

	var appliedManifest Manifest
	hasAppliedManifest := false
	var backupManifest Manifest
	hasBackupManifest := false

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
			if ch.Target == u.host.ManifestPath() {
				m, err := ParseManifest(cur.Data)
				if err != nil {
					return fmt.Errorf("revert %s: %w", u.ID(), err)
				}
				appliedManifest = m
				hasAppliedManifest = true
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
			if ch.Target == u.host.ManifestPath() {
				m, err := ParseManifest(cur.Data)
				if err != nil {
					return fmt.Errorf("revert %s: %w", u.ID(), err)
				}
				bm, err := ParseManifest(orig)
				if err != nil {
					return fmt.Errorf("revert %s: parse backup manifest: %w", u.ID(), err)
				}
				appliedManifest = m
				hasAppliedManifest = true
				backupManifest = bm
				hasBackupManifest = true
			}
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}

	// Pre-validate every delta repo (cleanliness + symlink ancestors) and
	// directory emptiness BEFORE mutating anything.
	var reposToRemove []string
	var reposToSweep []string
	var dirsToRemove []string
	var skippedNonEmpty []string
	if hasAppliedManifest {
		prevRepos := make(map[string]bool)
		prevDirs := make(map[string]bool)
		if hasBackupManifest {
			for _, pr := range backupManifest.Repos {
				prevRepos[pr.Path] = true
			}
			for _, pd := range backupManifest.CreatedDirs {
				prevDirs[pd] = true
			}
		}

		for _, rec := range appliedManifest.Repos {
			if !rec.CreatedByKit || prevRepos[rec.Path] {
				continue
			}
			if err := u.host.CheckNoSymlinkAncestors(ctx, rec.Path); err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
			rs, err := u.host.InspectRepo(ctx, rec.Path)
			if err != nil {
				return fmt.Errorf("revert %s: inspect %s: %w", u.ID(), rec.Path, err)
			}
			if !rs.Exists {
				reposToSweep = append(reposToSweep, rec.Path)
				continue
			}
			if rs.Symlink || !rs.IsGitRepo {
				return fmt.Errorf("revert %s: %w: %s is no longer a git repository", u.ID(), ErrPlanDrifted, rec.Path)
			}
			if rs.Dirty || !rs.CleanProven {
				return fmt.Errorf("revert %s: %w: %s (%s)", u.ID(), ErrRepoDirty, rec.Path, rs.DirtyReason)
			}
			reposToRemove = append(reposToRemove, rec.Path)
		}

		var candidateDirs []string
		for _, d := range appliedManifest.CreatedDirs {
			if prevDirs[d] {
				continue
			}
			if err := u.host.CheckNoSymlinkAncestors(ctx, d); err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
			candidateDirs = append(candidateDirs, d)
		}
		// Evaluate directory emptiness deepest-first BEFORE removing any repos so
		// unexpected user files cause a clean skip+warning rather than mid-revert failure.
		slices.SortFunc(candidateDirs, func(a, b string) int {
			if len(a) != len(b) {
				return len(b) - len(a)
			}
			return strings.Compare(b, a)
		})
		willRemove := make(map[string]bool, len(reposToRemove)*2+len(reposToSweep)+len(candidateDirs))
		for _, rp := range reposToRemove {
			willRemove[rp] = true
			willRemove[TombstonePath(rp)] = true
		}
		for _, rp := range reposToSweep {
			willRemove[TombstonePath(rp)] = true
		}
		for _, dp := range candidateDirs {
			entries, err := u.host.ListDir(ctx, dp)
			if err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
			hasUnexpected := false
			for _, name := range entries {
				if !willRemove[filepath.Join(dp, name)] {
					hasUnexpected = true
					break
				}
			}
			if hasUnexpected {
				skippedNonEmpty = append(skippedNonEmpty, dp)
				continue
			}
			dirsToRemove = append(dirsToRemove, dp)
			willRemove[dp] = true
		}
	}

	// 1. Sweep any leftover tombstones and remove kit-created clean repos in reverse order.
	for _, rp := range reposToSweep {
		if err := u.host.SweepTombstone(ctx, rp); err != nil {
			return fmt.Errorf("revert %s: %w", u.ID(), err)
		}
	}
	slices.Sort(reposToRemove)
	for i := len(reposToRemove) - 1; i >= 0; i-- {
		if err := u.host.RemoveRepo(ctx, reposToRemove[i]); err != nil {
			return fmt.Errorf("revert %s: %w", u.ID(), err)
		}
	}

	// 2. Remove kit-created empty directories deepest-first; report preserved non-empty dirs.
	for _, dp := range skippedNonEmpty {
		tx.Emit(contract.Event{
			Unit: u.ID(),
			Kind: contract.EventWarning,
			Text: fmt.Sprintf("Preserving non-empty directory %s during revert.", dp),
		})
	}
	for _, dp := range dirsToRemove {
		if err := u.host.RemoveEmptyDir(ctx, dp); err != nil {
			return fmt.Errorf("revert %s: %w", u.ID(), err)
		}
	}

	// 3. Restore or remove manifest file last so interrupted reverts keep the manifest.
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

func addDirsUpTo(set map[string]bool, root, target string) {
	cur := filepath.Clean(target)
	cleanRoot := filepath.Clean(root)
	for {
		set[cur] = true
		if cur == cleanRoot || cur == "/" || cur == "." {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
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

func verifyPreApplyFile(ctx context.Context, host Host, path string, planned FileState) error {
	cur, err := host.ReadFile(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || cur.Symlink != planned.Symlink || !bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

type planDigestPayload struct {
	Root           string            `json:"root"`
	ManifestPath   string            `json:"manifest_path"`
	ManifestExists bool              `json:"manifest_exists"`
	ManifestBefore []byte            `json:"manifest_before"`
	ManifestAfter  []byte            `json:"manifest_after"`
	CreateDirs     []string          `json:"create_dirs"`
	Repos          []RepoSpec        `json:"repos"`
	Blockers       []string          `json:"blockers"`
	Changes        []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	repos := make([]RepoSpec, len(b.repos))
	for i, rp := range b.repos {
		repos[i] = rp.spec
	}
	payload := planDigestPayload{
		Root:           b.cfg.Root,
		ManifestPath:   b.manifestPath,
		ManifestExists: b.manifestBefore.Exists,
		ManifestBefore: b.manifestBefore.Data,
		ManifestAfter:  b.manifestAfter,
		CreateDirs:     b.createDirs,
		Repos:          repos,
		Blockers:       b.blockers,
		Changes:        b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("workspace-" + hexSum[:16]), contract.Digest(hexSum)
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
