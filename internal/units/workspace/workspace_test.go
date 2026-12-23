package workspace_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/workspace"
)

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type staticInspector struct {
	self  platform.ProcessIdentity
	alive map[platform.ProcessIdentity]bool
}

func (s staticInspector) Self(context.Context) (platform.ProcessIdentity, error) { return s.self, nil }
func (s staticInspector) Alive(_ context.Context, id platform.ProcessIdentity) (bool, error) {
	return s.alive[id], nil
}

type revertTx struct {
	declared    map[string]bool
	backups     map[contract.BackupRef][]byte
	backupMeta  map[contract.BackupRef]workspace.FileMetadata
	failOnPath  string
	failedPaths map[string]bool
	events      []contract.Event
}

var (
	_ contract.Tx                = (*revertTx)(nil)
	_ workspace.BackupReader     = (*revertTx)(nil)
	_ workspace.BackupMetaReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) BackupMeta(ref contract.BackupRef) (workspace.FileMetadata, bool) {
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

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert write interruption")
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return os.Chmod(path, perm)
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

// faultHost wraps OSHost to inject a one-time interruption on RemoveRepo or
// RemoveEmptyDir, or to fail a specific CloneRepo call.
type faultHost struct {
	*workspace.OSHost
	failCloneName  string
	failRemovePath string
	failedOnce     map[string]bool
	onOwner        func(context.Context)
}

func (f *faultHost) Owner(ctx context.Context) (contract.Owner, error) {
	if f.onOwner != nil {
		f.onOwner(ctx)
	}
	return f.OSHost.Owner(ctx)
}

func (f *faultHost) CloneRepo(ctx context.Context, spec workspace.RepoSpec, destPath string) error {
	if f.failCloneName != "" && spec.Name == f.failCloneName {
		return errors.New("injected clone failure")
	}
	return f.OSHost.CloneRepo(ctx, spec, destPath)
}

func (f *faultHost) RemoveRepo(ctx context.Context, path string) error {
	if f.shouldFailOnce(path) {
		return errors.New("injected mid-revert repo remove interruption")
	}
	return f.OSHost.RemoveRepo(ctx, path)
}

func (f *faultHost) RemoveEmptyDir(ctx context.Context, path string) error {
	if f.shouldFailOnce(path) {
		return errors.New("injected mid-revert dir remove interruption")
	}
	return f.OSHost.RemoveEmptyDir(ctx, path)
}

func (f *faultHost) shouldFailOnce(path string) bool {
	if f.failRemovePath == "" || f.failRemovePath != path {
		return false
	}
	if f.failedOnce == nil {
		f.failedOnce = map[string]bool{}
	}
	if f.failedOnce[path] {
		return false
	}
	f.failedOnce[path] = true
	return true
}

func mustInitBareRepo(t *testing.T, dir, branch string) string {
	t.Helper()
	bare := filepath.Join(dir, "bare-"+branch+".git")
	seed := filepath.Join(dir, "seed-"+branch)
	runGitCmd(t, "", "init", "--bare", "--initial-branch="+branch, bare)
	runGitCmd(t, "", "init", "--initial-branch="+branch, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("# seed\n"), 0o600); err != nil {
		t.Fatalf("write seed README: %v", err)
	}
	runGitCmd(t, seed, "add", "README.md")
	runGitCmd(t, seed, "-c", "user.name=Lab", "-c", "user.email=lab", "commit", "-m", "init")
	runGitCmd(t, seed, "remote", "add", "origin", bare)
	runGitCmd(t, seed, "push", "origin", branch)
	return "file://" + bare
}

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...) //nolint:gosec // test helper invoking git
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = []string{
		"PATH=/usr/bin:/bin:/opt/homebrew/bin:/usr/local/bin",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"LC_ALL=C",
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func TestConfigValidationAndSecurityGuards(t *testing.T) {
	t.Parallel()
	const defaultRoot = "/tmp/wskit-default-workspace"

	// Reject relative root, traversal, and filesystem root.
	for _, badRoot := range []string{"relative/path", "/tmp/../etc", "/", ""} {
		if _, _, err := workspace.ParseConfig(defaultRoot, map[contract.ConfigKey]string{
			workspace.ConfigKeyRoot: badRoot,
		}); !errors.Is(err, workspace.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(root=%q) = %v, want ErrInvalidConfig", badRoot, err)
		}
	}

	// Reject unsafe repo URLs (ext::, http://, credentials/passwords, leading '-', traversal).
	for _, badURL := range []string{
		"ext::sh -c id",
		"http://example.invalid/org/repo.git",
		"https://token@example.invalid/org/repo.git",
		"ssh://git:secret@example.invalid/org/repo.git",
		"-u/tmp/upload-pack",
		"file:///tmp/../etc/repo.git",
	} {
		if err := workspace.ValidateRepoURL(badURL); !errors.Is(err, workspace.ErrUnsafeURL) {
			t.Fatalf("ValidateRepoURL(%q) = %v, want ErrUnsafeURL", badURL, err)
		}
	}

	// Accept safe HTTPS, SSH (including plain username without password), and clean file:// URLs.
	for _, okURL := range []string{
		"https://example.invalid/org/repo.git",
		"ssh://example.invalid/org/repo.git",
		"ssh://git@example.invalid/org/repo.git",
		"file:///tmp/clean-bare.git",
	} {
		if err := workspace.ValidateRepoURL(okURL); err != nil {
			t.Fatalf("ValidateRepoURL(%q) unexpected error: %v", okURL, err)
		}
	}

	// Verify BuildGitEnv forwards HOME and SSH_AUTH_SOCK when set and enforces BatchMode SSH.
	envMap := map[string]string{
		"HOME":          "/tmp/fake-home",
		"SSH_AUTH_SOCK": "/tmp/fake-agent.sock",
		"UNRELATED":     "drop-me",
	}
	gotEnv := workspace.BuildGitEnv(func(k string) (string, bool) {
		v, ok := envMap[k]
		return v, ok
	})
	wantEntries := []string{
		"GIT_SSH_COMMAND=ssh -o BatchMode=yes",
		"HOME=/tmp/fake-home",
		"SSH_AUTH_SOCK=/tmp/fake-agent.sock",
	}
	for _, want := range wantEntries {
		found := false
		for _, entry := range gotEnv {
			if entry == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("BuildGitEnv missing %q; got=%v", want, gotEnv)
		}
	}
	for _, entry := range gotEnv {
		if entry == "UNRELATED=drop-me" {
			t.Fatalf("BuildGitEnv leaked unrelated env var: %v", gotEnv)
		}
	}

	// Reject unsafe branch names and overlapping repo paths.
	for _, badBranch := range []string{"-flag", "main..other", "refs/heads/a.lock", "bad name"} {
		if err := workspace.ValidateBranchName(badBranch); !errors.Is(err, workspace.ErrInvalidConfig) {
			t.Fatalf("ValidateBranchName(%q) = %v, want ErrInvalidConfig", badBranch, err)
		}
	}
	overlapJSON := `[{"name":"a","url":"https://example.invalid/org/a.git","path":"projects/a"},{"name":"b","url":"https://example.invalid/org/b.git","path":"projects/a/nested"}]`
	if _, _, err := workspace.ParseConfig(defaultRoot, map[contract.ConfigKey]string{
		workspace.ConfigKeyRepos: overlapJSON,
	}); !errors.Is(err, workspace.ErrInvalidConfig) {
		t.Fatalf("ParseConfig(overlapping repos) = %v, want ErrInvalidConfig", err)
	}

	// Reject symlinked workspace root.
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	wskitDir := filepath.Join(realTmp, "wskit")
	realTarget := filepath.Join(realTmp, "real-ws")
	linkRoot := filepath.Join(realTmp, "link-ws")
	for _, d := range []string{wskitDir, realTarget} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.Symlink(realTarget, linkRoot); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	host := workspace.NewOSHost(
		workspace.WithManifestPath(filepath.Join(wskitDir, "workspace.toml")),
		workspace.WithDefaultRoot(linkRoot),
	)
	if _, err := workspace.New(host).Plan(context.Background(), contract.Inputs{}); !errors.Is(err, workspace.ErrSymlinkRefused) {
		t.Fatalf("Plan(symlink root) = %v, want ErrSymlinkRefused", err)
	}
}

func TestRealGitCloneVerifyDirtyGuardAndInterruptedRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	wskitDir := filepath.Join(realTmp, "wskit")
	remotesDir := filepath.Join(realTmp, "remotes")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	wsRoot := filepath.Join(realTmp, "workspace")
	existingUserDir := filepath.Join(wsRoot, "projects")
	for _, d := range []string{wskitDir, remotesDir, journalDir, existingUserDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	// Pre-existing user file inside projects/ MUST be preserved across Apply and Revert.
	userNote := filepath.Join(existingUserDir, "keep.txt")
	if err := os.WriteFile(userNote, []byte("user data\n"), 0o600); err != nil {
		t.Fatalf("write userNote: %v", err)
	}

	urlA := mustInitBareRepo(t, remotesDir, "main")
	urlB := mustInitBareRepo(t, remotesDir, "release")

	manifestPath := filepath.Join(wskitDir, "workspace.toml")
	osHost := workspace.NewOSHost(
		workspace.WithManifestPath(manifestPath),
		workspace.WithDefaultRoot(wsRoot),
	)
	fh := &faultHost{OSHost: osHost}
	u := workspace.New(fh)
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Providers:       map[contract.StateProviderName]contract.StateProvider{workspace.ProviderName: u.Provider()},
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc021-ws")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc021-ws"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	reposJSON, err := json.Marshal([]workspace.RepoSpec{
		{Name: "repo-a", URL: urlA, Branch: "main", Path: "projects/repo-a"},
		{Name: "repo-b", URL: urlB, Branch: "release", Path: "projects/repo-b"},
	})
	if err != nil {
		t.Fatalf("marshal repos: %v", err)
	}

	plan, err := eng.Plan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		workspace.ConfigKeyRoot:    wsRoot,
		workspace.ConfigKeySubdirs: "projects,scratch",
		workspace.ConfigKeyRepos:   string(reposJSON),
	}})
	if err != nil {
		t.Fatalf("engine.Plan: %v", err)
	}
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("engine.Apply: %v", err)
	}

	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}
	st, err := u.Status(ctx)
	if err != nil || !st.Applied {
		t.Fatalf("Status: %+v err=%v", st, err)
	}

	// Load real receipt from journal.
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
	desc, _ := u.Describe(ctx)
	rtx := &revertTx{declared: map[string]bool{}}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}

	repoAPath := filepath.Join(wsRoot, "projects", "repo-a")
	repoBPath := filepath.Join(wsRoot, "projects", "repo-b")
	scratchDir := filepath.Join(wsRoot, "scratch")

	// Dirty-repo safety guard: dirty file in repo-b MUST block Revert BEFORE mutating anything!
	dirtyFile := filepath.Join(repoBPath, "uncommitted.txt")
	if err := os.WriteFile(dirtyFile, []byte("wip\n"), 0o600); err != nil {
		t.Fatalf("write dirtyFile: %v", err)
	}
	if err := workspace.New(fh).Revert(ctx, rtx, receipt); !errors.Is(err, workspace.ErrRepoDirty) {
		t.Fatalf("Revert(dirty repo-b) = %v, want ErrRepoDirty", err)
	}
	if _, err := os.Stat(repoAPath); err != nil {
		t.Fatalf("repo-a must stay intact when dirty check aborts Revert: %v", err)
	}
	if _, err := os.Stat(manifestPath); err != nil {
		t.Fatalf("manifest must stay intact when dirty check aborts Revert: %v", err)
	}
	if err := os.Remove(dirtyFile); err != nil {
		t.Fatalf("remove dirtyFile: %v", err)
	}

	// Interrupt Revert at EVERY boundary (repo-b, repo-a, scratch dir, manifest)
	// and resume with a fresh workspace.New(fh) each time!
	for _, failHostPath := range []string{repoBPath, repoAPath, scratchDir} {
		fh.failRemovePath = failHostPath
		if err := workspace.New(fh).Revert(ctx, rtx, receipt); err == nil {
			t.Fatalf("expected injected interruption on %s", failHostPath)
		}
	}
	fh.failRemovePath = ""
	rtx.failOnPath = manifestPath
	if err := workspace.New(fh).Revert(ctx, rtx, receipt); err == nil {
		t.Fatalf("expected injected interruption on %s", manifestPath)
	}
	rtx.failOnPath = ""
	if err := workspace.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("final resumed Revert: %v", err)
	}

	// Confirm kit-created repos, scratch dir, and manifest are gone, while
	// pre-existing projects/ and userNote are preserved!
	for _, gone := range []string{repoAPath, repoBPath, scratchDir, manifestPath} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s removed on Revert, got err=%v", gone, err)
		}
	}
	if got, err := os.ReadFile(userNote); err != nil || string(got) != "user data\n" { //nolint:gosec // temp file
		t.Fatalf("pre-existing userNote lost: got=%q err=%v", got, err)
	}

	// Repeat Revert MUST be idempotent.
	if err := workspace.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}

func TestApplyRollbackOnSecondRepoFailureAndOriginMismatchGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	wskitDir := filepath.Join(realTmp, "wskit")
	remotesDir := filepath.Join(realTmp, "remotes")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	wsRoot := filepath.Join(realTmp, "workspace")
	for _, d := range []string{wskitDir, remotesDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	urlA := mustInitBareRepo(t, remotesDir, "main")
	urlB := mustInitBareRepo(t, remotesDir, "dev")

	manifestPath := filepath.Join(wskitDir, "workspace.toml")
	fh := &faultHost{
		OSHost: workspace.NewOSHost(
			workspace.WithManifestPath(manifestPath),
			workspace.WithDefaultRoot(wsRoot),
		),
		failCloneName: "repo-b",
	}
	u := workspace.New(fh)
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Providers:       map[contract.StateProviderName]contract.StateProvider{workspace.ProviderName: u.Provider()},
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc021-rb")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc021-rb"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	reposJSON, _ := json.Marshal([]workspace.RepoSpec{
		{Name: "repo-a", URL: urlA, Path: "repo-a"},
		{Name: "repo-b", URL: urlB, Path: "repo-b"},
	})
	plan, err := eng.Plan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		workspace.ConfigKeyRoot:    wsRoot,
		workspace.ConfigKeySubdirs: "scratch",
		workspace.ConfigKeyRepos:   string(reposJSON),
	}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := eng.Apply(ctx, u, plan); err == nil {
		t.Fatalf("expected Apply failure on repo-b clone")
	}

	// Real engine rollback via WorkspaceStateProvider MUST have removed repo-a,
	// scratch, and wsRoot!
	for _, gone := range []string{filepath.Join(wsRoot, "repo-a"), filepath.Join(wsRoot, "scratch"), wsRoot, manifestPath} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s rolled back on failed Apply, got err=%v", gone, err)
		}
	}

	// Existing repo with a mismatched origin URL MUST be refused in Plan.
	fh.failCloneName = ""
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatalf("mkdir wsRoot: %v", err)
	}
	existingRepo := filepath.Join(wsRoot, "repo-a")
	runGitCmd(t, "", "clone", "--", urlA, existingRepo)
	mismatchJSON, _ := json.Marshal([]workspace.RepoSpec{
		{Name: "repo-a", URL: urlB, Path: "repo-a"},
	})
	if _, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{
		workspace.ConfigKeyRoot:  wsRoot,
		workspace.ConfigKeyRepos: string(mismatchJSON),
	}}); !errors.Is(err, workspace.ErrRepoMismatch) {
		t.Fatalf("Plan(mismatched origin) = %v, want ErrRepoMismatch", err)
	}
}

func TestCleanlinessFailClosedIgnoredStashUnpushedAndMissingGit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	wskitDir := filepath.Join(realTmp, "wskit")
	remotesDir := filepath.Join(realTmp, "remotes")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	wsRoot := filepath.Join(realTmp, "workspace")
	for _, d := range []string{wskitDir, remotesDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	urlA := mustInitBareRepo(t, remotesDir, "main")
	manifestPath := filepath.Join(wskitDir, "workspace.toml")
	host := workspace.NewOSHost(workspace.WithManifestPath(manifestPath), workspace.WithDefaultRoot(wsRoot))
	u := workspace.New(host)
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Providers:       map[contract.StateProviderName]contract.StateProvider{workspace.ProviderName: u.Provider()},
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc021-clean")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc021-clean"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	reposJSON, _ := json.Marshal([]workspace.RepoSpec{{Name: "repo-a", URL: urlA, Branch: "main", Path: "repo-a"}})
	plan, err := eng.Plan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		workspace.ConfigKeyRoot:    wsRoot,
		workspace.ConfigKeySubdirs: "",
		workspace.ConfigKeyRepos:   string(reposJSON),
	}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	entries, _ := os.ReadDir(filepath.Join(journalDir, "receipts"))
	rawReceipt, _ := os.ReadFile(filepath.Join(journalDir, "receipts", entries[0].Name())) //nolint:gosec // temp receipt
	var receipt contract.Receipt
	if err := json.Unmarshal(rawReceipt, &receipt); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	rtx := &revertTx{declared: map[string]bool{manifestPath: true}}
	repoAPath := filepath.Join(wsRoot, "repo-a")

	// 1. Missing/unresolvable git MUST fail closed (ErrRepoDirty) and never RemoveAll!
	badGitHost := workspace.NewOSHost(
		workspace.WithManifestPath(manifestPath),
		workspace.WithDefaultRoot(wsRoot),
		workspace.WithGitPath("/nonexistent/git-bin"),
	)
	if err := workspace.New(badGitHost).Revert(ctx, rtx, receipt); !errors.Is(err, workspace.ErrRepoDirty) {
		t.Fatalf("Revert(unresolvable git) = %v, want ErrRepoDirty", err)
	}
	if _, err := os.Stat(repoAPath); err != nil {
		t.Fatalf("repo-a must stay intact when git fails: %v", err)
	}

	// 2. Ignored file MUST block Revert with ErrRepoDirty!
	if err := os.WriteFile(filepath.Join(repoAPath, ".git", "info", "exclude"), []byte("*.ignored\n"), 0o600); err != nil {
		t.Fatalf("write exclude: %v", err)
	}
	ignoredFile := filepath.Join(repoAPath, "notes.ignored")
	if err := os.WriteFile(ignoredFile, []byte("local notes\n"), 0o600); err != nil {
		t.Fatalf("write ignoredFile: %v", err)
	}
	if err := workspace.New(host).Revert(ctx, rtx, receipt); !errors.Is(err, workspace.ErrRepoDirty) {
		t.Fatalf("Revert(ignored file) = %v, want ErrRepoDirty", err)
	}
	_ = os.Remove(ignoredFile)

	// 3. Stashed change MUST block Revert with ErrRepoDirty!
	if err := os.WriteFile(filepath.Join(repoAPath, "README.md"), []byte("stashed\n"), 0o600); err != nil {
		t.Fatalf("modify README: %v", err)
	}
	runGitCmd(t, repoAPath, "-c", "user.name=Lab", "-c", "user.email=lab", "stash", "push", "-m", "wip")
	if err := workspace.New(host).Revert(ctx, rtx, receipt); !errors.Is(err, workspace.ErrRepoDirty) {
		t.Fatalf("Revert(git stash) = %v, want ErrRepoDirty", err)
	}
	runGitCmd(t, repoAPath, "stash", "drop")

	// 4. Unpushed local commit MUST block Revert with ErrRepoDirty!
	if err := os.WriteFile(filepath.Join(repoAPath, "README.md"), []byte("unpushed\n"), 0o600); err != nil {
		t.Fatalf("modify README: %v", err)
	}
	runGitCmd(t, repoAPath, "add", "README.md")
	runGitCmd(t, repoAPath, "-c", "user.name=Lab", "-c", "user.email=lab", "commit", "-m", "local commit")
	if err := workspace.New(host).Revert(ctx, rtx, receipt); !errors.Is(err, workspace.ErrRepoDirty) {
		t.Fatalf("Revert(unpushed commit) = %v, want ErrRepoDirty", err)
	}
}

func TestReplaceReceiptDeltaRevertTombstoneSweepAndNonEmptyDirPreservation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	wskitDir := filepath.Join(realTmp, "wskit")
	remotesDir := filepath.Join(realTmp, "remotes")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	wsRoot := filepath.Join(realTmp, "workspace")
	for _, d := range []string{wskitDir, remotesDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	urlA := mustInitBareRepo(t, remotesDir, "main")
	urlB := mustInitBareRepo(t, remotesDir, "dev")

	manifestPath := filepath.Join(wskitDir, "workspace.toml")
	host := workspace.NewOSHost(workspace.WithManifestPath(manifestPath), workspace.WithDefaultRoot(wsRoot))
	u := workspace.New(host)
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Providers:       map[contract.StateProviderName]contract.StateProvider{workspace.ProviderName: u.Provider()},
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc021-delta")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc021-delta"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	// Apply 1: repo-a + scratch.
	repos1, _ := json.Marshal([]workspace.RepoSpec{{Name: "repo-a", URL: urlA, Branch: "main", Path: "repo-a"}})
	plan1, err := eng.Plan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		workspace.ConfigKeyRoot:    wsRoot,
		workspace.ConfigKeySubdirs: "scratch",
		workspace.ConfigKeyRepos:   string(repos1),
	}})
	if err != nil {
		t.Fatalf("Plan(1): %v", err)
	}
	if err := eng.Apply(ctx, u, plan1); err != nil {
		t.Fatalf("Apply(1): %v", err)
	}
	manifestAfter1, err := os.ReadFile(manifestPath) //nolint:gosec // temp file
	if err != nil {
		t.Fatalf("read manifestAfter1: %v", err)
	}

	// Apply 2: add repo-b + extra (replaces manifest).
	repos2, _ := json.Marshal([]workspace.RepoSpec{
		{Name: "repo-a", URL: urlA, Branch: "main", Path: "repo-a"},
		{Name: "repo-b", URL: urlB, Branch: "dev", Path: "repo-b"},
	})
	plan2, err := eng.Plan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		workspace.ConfigKeyRoot:    wsRoot,
		workspace.ConfigKeySubdirs: "scratch,extra",
		workspace.ConfigKeyRepos:   string(repos2),
	}})
	if err != nil {
		t.Fatalf("Plan(2): %v", err)
	}
	if err := eng.Apply(ctx, u, plan2); err != nil {
		t.Fatalf("Apply(2): %v", err)
	}

	// Load Apply 2's replace receipt and backup manifest.
	receiptFiles, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(receiptFiles) != 2 {
		t.Fatalf("expected 2 receipts, got %v err=%v", receiptFiles, err)
	}
	var replaceReceipt contract.Receipt
	for _, rf := range receiptFiles {
		raw, _ := os.ReadFile(filepath.Join(journalDir, "receipts", rf.Name())) //nolint:gosec // temp receipt
		var cand contract.Receipt
		if err := json.Unmarshal(raw, &cand); err == nil {
			for _, ch := range cand.Changes {
				if ch.Target == manifestPath && ch.Action == contract.ActionReplace {
					replaceReceipt = cand
				}
			}
		}
	}
	if replaceReceipt.RunID == "" {
		t.Fatalf("did not find ActionReplace receipt for Apply 2")
	}
	backupDir := filepath.Join(journalDir, "backups", string(replaceReceipt.RunID))
	rawMan, _ := os.ReadFile(filepath.Join(backupDir, "manifest.json")) //nolint:gosec // temp manifest
	var engMan engine.Manifest
	_ = json.Unmarshal(rawMan, &engMan)
	rtx := &revertTx{
		declared:   map[string]bool{manifestPath: true},
		backups:    map[contract.BackupRef][]byte{},
		backupMeta: map[contract.BackupRef]workspace.FileMetadata{},
	}
	for _, ch := range replaceReceipt.Changes {
		if ch.Action == contract.ActionReplace && ch.Target == manifestPath {
			for _, en := range engMan.Entries {
				if en.Kind == engine.KindFile && en.Path == manifestPath {
					b, _ := os.ReadFile(filepath.Join(backupDir, en.Data)) //nolint:gosec // temp backup
					rtx.backups[ch.Backup] = b
					rtx.backupMeta[ch.Backup] = workspace.FileMetadata{
						Mode:  en.Mode,
						Owner: contract.Owner{UID: en.UID, GID: en.GID},
					}
				}
			}
		}
	}

	// Med 6: add user file inside extra/ -> Revert MUST preserve extra/user.txt and emit EventWarning.
	extraUserFile := filepath.Join(wsRoot, "extra", "user.txt")
	if err := os.WriteFile(extraUserFile, []byte("keep me\n"), 0o600); err != nil {
		t.Fatalf("write extraUserFile: %v", err)
	}
	// Med 5: simulate an interrupted tombstone rename of repo-b -> Revert MUST sweep tombstone cleanly!
	repoBPath := filepath.Join(wsRoot, "repo-b")
	tombPath := workspace.TombstonePath(repoBPath)
	if err := os.Rename(repoBPath, tombPath); err != nil {
		t.Fatalf("simulate tombstone rename: %v", err)
	}

	if err := workspace.New(host).Revert(ctx, rtx, replaceReceipt); err != nil {
		t.Fatalf("Revert(replace receipt): %v", err)
	}

	// Tombstone swept, repo-a + scratch from Apply 1 PRESERVED, extra/user.txt PRESERVED, manifest restored!
	if _, err := os.Stat(tombPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected tombstone %s swept, got err=%v", tombPath, err)
	}
	if _, err := os.Stat(filepath.Join(wsRoot, "repo-a")); err != nil {
		t.Fatalf("High 3 violated: Apply 1 repo-a should be preserved on Apply 2 revert: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wsRoot, "scratch")); err != nil {
		t.Fatalf("High 3 violated: Apply 1 scratch should be preserved on Apply 2 revert: %v", err)
	}
	if got, err := os.ReadFile(extraUserFile); err != nil || string(got) != "keep me\n" { //nolint:gosec // temp file
		t.Fatalf("Med 6 violated: extra/user.txt lost: got=%q err=%v", got, err)
	}
	sawWarn := false
	for _, ev := range rtx.events {
		if ev.Kind == contract.EventWarning {
			sawWarn = true
		}
	}
	if !sawWarn {
		t.Fatalf("expected EventWarning for preserved non-empty directory, got events=%+v", rtx.events)
	}
	if gotMan, _ := os.ReadFile(manifestPath); !bytes.Equal(gotMan, manifestAfter1) { //nolint:gosec // temp file
		t.Fatalf("manifest not restored to Apply 1 state")
	}
}

func TestFreshProviderResumeRestoresInterruptedApply(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	wskitDir := filepath.Join(realTmp, "wskit")
	remotesDir := filepath.Join(realTmp, "remotes")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	wsRoot := filepath.Join(realTmp, "workspace")
	for _, d := range []string{wskitDir, remotesDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	urlA := mustInitBareRepo(t, remotesDir, "main")
	manifestPath := filepath.Join(wskitDir, "workspace.toml")
	reposJSON, err := json.Marshal([]workspace.RepoSpec{
		{Name: "repo-a", URL: urlA, Branch: "main", Path: "repo-a"},
	})
	if err != nil {
		t.Fatalf("marshal repos: %v", err)
	}
	inputs := contract.Inputs{Config: map[contract.ConfigKey]string{
		workspace.ConfigKeyRoot:    wsRoot,
		workspace.ConfigKeySubdirs: "scratch",
		workspace.ConfigKeyRepos:   string(reposJSON),
	}}

	// Process 1: Apply mutates layout via SetState, then gets cancelled before
	// writing the manifest, leaving an unfinished StatusApplying record.
	ctx1, cancel1 := context.WithCancel(ctx)
	defer cancel1()
	fh1 := &faultHost{
		OSHost: workspace.NewOSHost(
			workspace.WithManifestPath(manifestPath),
			workspace.WithDefaultRoot(wsRoot),
		),
		onOwner: func(callCtx context.Context) {
			cancel1()
			<-callCtx.Done()
		},
	}
	u1 := workspace.New(fh1)
	proc1 := platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc021-resume", StartTime: "proc-1"}
	eng1, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Grace:           10 * time.Millisecond,
		Providers:       map[contract.StateProviderName]contract.StateProvider{workspace.ProviderName: u1.Provider()},
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc021-resume")),
		Inspector:       fakeInspector{id: proc1},
	})
	if err != nil {
		t.Fatalf("engine.New(1): %v", err)
	}
	plan1, err := eng1.Plan(ctx, u1, inputs)
	if err != nil {
		t.Fatalf("Plan(1): %v", err)
	}
	if err := eng1.Apply(ctx1, u1, plan1); !errors.Is(err, engine.ErrCancelled) {
		t.Fatalf("Apply(1) = %v, want ErrCancelled", err)
	}
	for _, created := range []string{wsRoot, filepath.Join(wsRoot, "scratch"), filepath.Join(wsRoot, "repo-a")} {
		if _, err := os.Stat(created); err != nil {
			t.Fatalf("expected %s created before interruption: %v", created, err)
		}
	}

	// Process 2: Brand-new StateProvider (never had Track called) must restore
	// and pass engine's post-restore Snapshot verification without ErrRestoreMismatch.
	host2 := workspace.NewOSHost(
		workspace.WithManifestPath(manifestPath),
		workspace.WithDefaultRoot(wsRoot),
	)
	u2 := workspace.New(host2)
	proc2 := platform.ProcessIdentity{PID: os.Getpid() + 1, BootID: "boot-epc021-resume", StartTime: "proc-2"}
	eng2, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Providers:       map[contract.StateProviderName]contract.StateProvider{workspace.ProviderName: u2.Provider()},
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc021-resume")),
		Inspector:       staticInspector{self: proc2, alive: map[platform.ProcessIdentity]bool{proc2: true}},
	})
	if err != nil {
		t.Fatalf("engine.New(2): %v", err)
	}
	res, err := eng2.Resume(ctx, nil, engine.ResumeOptions{RestoreOnly: true})
	if err != nil {
		t.Fatalf("fresh-provider Resume failed: %v", err)
	}
	if res.Action != engine.ResumeRestored {
		t.Fatalf("Resume action = %q, want %q", res.Action, engine.ResumeRestored)
	}
	for _, gone := range []string{filepath.Join(wsRoot, "repo-a"), filepath.Join(wsRoot, "scratch"), wsRoot, manifestPath} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s removed by fresh-provider Resume, got err=%v", gone, err)
		}
	}
}

func TestCleanlinessFailClosedDetachedHeadUnpushedTagAndLinkedWorktree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	wskitDir := filepath.Join(realTmp, "wskit")
	remotesDir := filepath.Join(realTmp, "remotes")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	wsRoot := filepath.Join(realTmp, "workspace")
	for _, d := range []string{wskitDir, remotesDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	urlA := mustInitBareRepo(t, remotesDir, "main")
	manifestPath := filepath.Join(wskitDir, "workspace.toml")
	host := workspace.NewOSHost(workspace.WithManifestPath(manifestPath), workspace.WithDefaultRoot(wsRoot))
	u := workspace.New(host)
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, t.TempDir()),
		Providers:       map[contract.StateProviderName]contract.StateProvider{workspace.ProviderName: u.Provider()},
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc021-clean2")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc021-clean2"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	reposJSON, _ := json.Marshal([]workspace.RepoSpec{{Name: "repo-a", URL: urlA, Branch: "main", Path: "repo-a"}})
	plan, err := eng.Plan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		workspace.ConfigKeyRoot:    wsRoot,
		workspace.ConfigKeySubdirs: "",
		workspace.ConfigKeyRepos:   string(reposJSON),
	}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	entries, _ := os.ReadDir(filepath.Join(journalDir, "receipts"))
	rawReceipt, _ := os.ReadFile(filepath.Join(journalDir, "receipts", entries[0].Name())) //nolint:gosec // temp receipt
	var receipt contract.Receipt
	if err := json.Unmarshal(rawReceipt, &receipt); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	rtx := &revertTx{declared: map[string]bool{manifestPath: true}}
	repoAPath := filepath.Join(wsRoot, "repo-a")

	// 1. Detached HEAD MUST block Revert with ErrRepoDirty even with no unpushed commits.
	runGitCmd(t, repoAPath, "checkout", "--detach", "HEAD")
	if err := workspace.New(host).Revert(ctx, rtx, receipt); !errors.Is(err, workspace.ErrRepoDirty) {
		t.Fatalf("Revert(detached HEAD) = %v, want ErrRepoDirty", err)
	}
	if _, err := os.Stat(repoAPath); err != nil {
		t.Fatalf("repo-a must stay intact on detached HEAD refusal: %v", err)
	}
	runGitCmd(t, repoAPath, "checkout", "main")

	// 2. Unpushed tag pointing to a local-only commit MUST block Revert with ErrRepoDirty.
	if err := os.WriteFile(filepath.Join(repoAPath, "README.md"), []byte("tagged-only\n"), 0o600); err != nil {
		t.Fatalf("modify README: %v", err)
	}
	runGitCmd(t, repoAPath, "add", "README.md")
	runGitCmd(t, repoAPath, "-c", "user.name=Lab", "-c", "user.email=lab", "commit", "-m", "tagged commit")
	runGitCmd(t, repoAPath, "tag", "local-unpushed")
	runGitCmd(t, repoAPath, "reset", "--hard", "origin/main")
	if err := workspace.New(host).Revert(ctx, rtx, receipt); !errors.Is(err, workspace.ErrRepoDirty) {
		t.Fatalf("Revert(unpushed tag) = %v, want ErrRepoDirty", err)
	}
	if _, err := os.Stat(repoAPath); err != nil {
		t.Fatalf("repo-a must stay intact on unpushed tag refusal: %v", err)
	}
	runGitCmd(t, repoAPath, "tag", "-d", "local-unpushed")

	// 3. Linked git worktree MUST block Revert with ErrRepoDirty.
	linkedWT := filepath.Join(realTmp, "linked-wt")
	runGitCmd(t, repoAPath, "worktree", "add", "--detach", linkedWT)
	if err := workspace.New(host).Revert(ctx, rtx, receipt); !errors.Is(err, workspace.ErrRepoDirty) {
		t.Fatalf("Revert(linked worktree) = %v, want ErrRepoDirty", err)
	}
	if _, err := os.Stat(repoAPath); err != nil {
		t.Fatalf("repo-a must stay intact on linked worktree refusal: %v", err)
	}
	runGitCmd(t, repoAPath, "worktree", "remove", "--force", linkedWT)

	// 4. Once clean again, Revert succeeds.
	if err := workspace.New(host).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("Revert(clean after removing guards) = %v, want nil", err)
	}
	if _, err := os.Stat(repoAPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected repo-a removed on clean Revert, got err=%v", err)
	}
}
