package snapshots_test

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
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/snapshots"
)

func sha256Hex(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type fakeHost struct {
	*snapshots.OSHost
	root            string
	detected        snapshots.Backend
	resolvedDataset string
	createErr       error
	createCalls     int
	detectCalls     int
}

func (f *fakeHost) ReadFile(ctx context.Context, path string) (snapshots.FileState, error) {
	if f.root != "" {
		path = filepath.Join(f.root, path)
	}
	return f.OSHost.ReadFile(ctx, path)
}

func (f *fakeHost) DetectBackend(context.Context, string) (snapshots.Backend, error) {
	f.detectCalls++
	return f.detected, nil
}

func (f *fakeHost) ResolveZFSDataset(context.Context, string) (string, error) {
	if f.resolvedDataset != "" {
		return f.resolvedDataset, nil
	}
	return "rpool/ROOT/ubuntu", nil
}

func (f *fakeHost) CreateSnapshot(_ context.Context, tx contract.Tx, backend snapshots.Backend, cfg snapshots.Config) (string, error) {
	f.createCalls++
	if tx == nil {
		return "", errors.New("expected non-nil tx for contained snapshot execution")
	}
	if f.createErr != nil {
		return "", f.createErr
	}
	if backend == snapshots.BackendZFS {
		if cfg.ZFSDataset == "" {
			return "", errors.New("expected resolved zfs dataset from Plan")
		}
		return cfg.ZFSDataset + "@wskit-" + cfg.Label, nil
	}
	return filepath.Join(cfg.DestDir, "wskit-"+cfg.Label), nil
}

type revertTx struct {
	root       string
	declared   map[string]bool
	backups    map[contract.BackupRef][]byte
	backupMeta map[contract.BackupRef]snapshots.FileMetadata
	failPath   string
	failedOnce map[string]bool
	events     []contract.Event
	ranCmds    []contract.Command
}

func (r *revertTx) resolve(path string) string {
	if r.root == "" {
		return path
	}
	return filepath.Join(r.root, path)
}

var (
	_ contract.Tx                = (*revertTx)(nil)
	_ snapshots.BackupReader     = (*revertTx)(nil)
	_ snapshots.BackupMetaReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) BackupMeta(ref contract.BackupRef) (snapshots.FileMetadata, bool) {
	m, ok := r.backupMeta[ref]
	return m, ok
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
	realPath := r.resolve(path)
	if err := os.WriteFile(realPath, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return os.Chmod(realPath, perm)
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert remove interruption")
	}
	if err := os.Remove(r.resolve(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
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
func (r *revertTx) Run(_ context.Context, c contract.Command) (contract.CommandResult, error) {
	r.ranCmds = append(r.ranCmds, c)
	return contract.CommandResult{ExitCode: 0}, nil
}

func TestConfigValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   map[contract.ConfigKey]string
	}{
		{"unknown_key", map[contract.ConfigKey]string{contract.ConfigKey("snapshots.extra"): "1"}},
		{"bad_backend", map[contract.ConfigKey]string{snapshots.ConfigKeyBackend: "ext4"}},
		{"bad_label", map[contract.ConfigKey]string{snapshots.ConfigKeyLabel: "../bad"}},
		{"bad_target_flag", map[contract.ConfigKey]string{snapshots.ConfigKeyTarget: "-flag"}},
		{"relative_target", map[contract.ConfigKey]string{snapshots.ConfigKeyTarget: "rpool/ROOT"}},
		{"bad_zfs_dataset", map[contract.ConfigKey]string{snapshots.ConfigKeyZFSDataset: "rpool@bad"}},
		{"relative_dest_dir", map[contract.ConfigKey]string{snapshots.ConfigKeyDestDir: "relative/snaps"}},
		{"max_keep_zero", map[contract.ConfigKey]string{snapshots.ConfigKeyMaxKeep: "0"}},
	} {
		if _, _, err := snapshots.ParseConfig(tc.in); !errors.Is(err, snapshots.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(%s) = %v, want ErrInvalidConfig", tc.name, err)
		}
	}
	// Prove real OSHost.CreateSnapshot executes btrfs and zfs snapshot commands through tx.Run!
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fakeBtrfs := filepath.Join(realTmp, "btrfs")
	fakeZFS := filepath.Join(realTmp, "zfs")
	osHost := snapshots.NewOSHost(
		snapshots.WithOS("linux"),
		snapshots.WithBtrfsPath(fakeBtrfs),
		snapshots.WithZFSPath(fakeZFS),
	)
	recTx := &revertTx{}
	btrfsCfg := snapshots.Config{Target: "/", DestDir: filepath.Join(realTmp, "snaps"), Label: "baseline"}
	if ref, err := osHost.CreateSnapshot(context.Background(), recTx, snapshots.BackendBtrfs, btrfsCfg); err != nil || ref != filepath.Join(btrfsCfg.DestDir, "wskit-baseline") {
		t.Fatalf("OSHost.CreateSnapshot(btrfs) = (%q, %v)", ref, err)
	}
	zfsCfg := snapshots.Config{Target: "/", ZFSDataset: "rpool/ROOT/ubuntu", Label: "baseline"}
	if ref, err := osHost.CreateSnapshot(context.Background(), recTx, snapshots.BackendZFS, zfsCfg); err != nil || ref != "rpool/ROOT/ubuntu@wskit-baseline" {
		t.Fatalf("OSHost.CreateSnapshot(zfs) = (%q, %v)", ref, err)
	}
	if len(recTx.ranCmds) != 2 {
		t.Fatalf("expected 2 commands via tx.Run, got %d: %+v", len(recTx.ranCmds), recTx.ranCmds)
	}
	if len(recTx.ranCmds[0].Argv) != 7 || recTx.ranCmds[0].Argv[0] != fakeBtrfs || recTx.ranCmds[0].Timeout <= 0 {
		t.Fatalf("unexpected btrfs tx.Run command: %+v", recTx.ranCmds[0])
	}
	if len(recTx.ranCmds[1].Argv) != 4 || recTx.ranCmds[1].Argv[0] != fakeZFS || recTx.ranCmds[1].Argv[3] != "rpool/ROOT/ubuntu@wskit-baseline" || recTx.ranCmds[1].Timeout <= 0 {
		t.Fatalf("unexpected zfs tx.Run command: %+v", recTx.ranCmds[1])
	}
}

func TestAC1SnapshotOutcomesNeverChangeExitCodeAndRevertNeverDependsOnSnapshots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Exercise all 5 non-fatal backend scenarios: taken (btrfs), taken (zfs with explicit dataset),
	// taken (zfs with Plan-derived dataset), unsupported (ext4/none), and backend error (simulated ENOSPC).
	for _, tc := range []struct {
		name           string
		detected       snapshots.Backend
		zfsDataset     string
		createErr      error
		wantStatus     snapshots.Status
		wantCannotUndo bool
	}{
		{"btrfs_taken", snapshots.BackendBtrfs, "", nil, snapshots.StatusTaken, true},
		{"zfs_taken_explicit", snapshots.BackendZFS, "rpool/ROOT/ubuntu", nil, snapshots.StatusTaken, true},
		{"zfs_taken_derived", snapshots.BackendZFS, "", nil, snapshots.StatusTaken, true},
		{"unsupported_ext4", snapshots.BackendNone, "", nil, snapshots.StatusUnsupported, false},
		{"btrfs_tool_failed", snapshots.BackendBtrfs, "", errors.New("no space left on device"), snapshots.StatusFailed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			realTmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("EvalSymlinks: %v", err)
			}
			fsRoot := filepath.Join(realTmp, "fsroot")
			configRel := "/etc/wskit/snapshots.toml"
			configPath := filepath.Join(fsRoot, configRel)
			journalDir := filepath.Join(realTmp, "journal")
			lockPath := filepath.Join(realTmp, "host.lock")
			for _, d := range []string{filepath.Dir(configPath), journalDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatalf("mkdir %s: %v", d, err)
				}
			}
			fh := &fakeHost{
				OSHost:    snapshots.NewOSHost(snapshots.WithConfigPath(configRel), snapshots.WithOS("linux")),
				root:      fsRoot,
				detected:  tc.detected,
				createErr: tc.createErr,
			}
			u := snapshots.New(fh)
			desc, err := u.Describe(ctx)
			if err != nil || len(desc.Irreversible) == 0 {
				t.Fatalf("Describe.Irreversible must declare non-deleted snapshots, got (%+v, %v)", desc, err)
			}
			// Use a test Root with ScopeUser per Wave 1 root-admission contract (a9c4087)
			// while the unit itself keeps Describe().Scope == ScopeRoot.
			eng, err := engine.New(engine.Options{
				JournalDir:      journalDir,
				HostLock:        lockPath,
				Root:            fsRoot,
				PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
				Scope:           contract.ScopeUser,
				Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc020-" + tc.name)),
				Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc020-" + tc.name}},
			})
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}

			inCfg := map[contract.ConfigKey]string{
				snapshots.ConfigKeyLabel: "baseline",
			}
			if tc.zfsDataset != "" {
				inCfg[snapshots.ConfigKeyZFSDataset] = tc.zfsDataset
			}
			plan, err := eng.Plan(ctx, u, contract.Inputs{Config: inCfg})
			if err != nil {
				t.Fatalf("engine.Plan: %v", err)
			}
			if tc.wantCannotUndo && len(plan.CannotUndo) == 0 {
				t.Fatalf("Plan(%s).CannotUndo must be non-empty", tc.name)
			}
			if !tc.wantCannotUndo && len(plan.CannotUndo) != 0 {
				t.Fatalf("Plan(%s).CannotUndo = %v, want empty", tc.name, plan.CannotUndo)
			}
			if err := eng.Apply(ctx, u, plan); err != nil {
				t.Fatalf("AC-1 violated: engine.Apply failed on %s: %v", tc.name, err)
			}
			raw, err := os.ReadFile(configPath) //nolint:gosec // temp file
			if err != nil {
				t.Fatalf("read record: %v", err)
			}
			rec, err := snapshots.ParseRecord(raw)
			if err != nil || len(rec.Entries) != 1 || rec.Entries[0].Status != tc.wantStatus {
				t.Fatalf("record = %+v err=%v, want status=%q", rec, err, tc.wantStatus)
			}
			// Verify planned After digest matches written record on nominal paths (taken/unsupported).
			if tc.wantStatus != snapshots.StatusFailed && len(plan.Changes) == 1 && plan.Changes[0].After != "" {
				if gotDigest := sha256Hex(raw); gotDigest != plan.Changes[0].After {
					t.Fatalf("written record digest %s != planned After %s", gotDigest, plan.Changes[0].After)
				}
			}

			// Repeat Apply on a taken label MUST be idempotent (0 extra CreateSnapshot calls, ActionNone).
			if tc.wantStatus == snapshots.StatusTaken {
				beforeRepeat := fh.createCalls
				plan2, err := eng.Plan(ctx, u, contract.Inputs{Config: inCfg})
				if err != nil {
					t.Fatalf("repeat Plan(%s): %v", tc.name, err)
				}
				if len(plan2.Changes) != 1 || plan2.Changes[0].Action != contract.ActionNone {
					t.Fatalf("repeat Plan(%s) changes = %+v, want ActionNone", tc.name, plan2.Changes)
				}
				if err := eng.Apply(ctx, u, plan2); err != nil {
					t.Fatalf("repeat Apply(%s): %v", tc.name, err)
				}
				if fh.createCalls != beforeRepeat {
					t.Fatalf("repeat Apply(%s) called CreateSnapshot again (%d -> %d)", tc.name, beforeRepeat, fh.createCalls)
				}
			}

			// AC-1 + AC-2: Revert NEVER calls snapshot tools and resumes cleanly after interruption!
			entries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
			if err != nil || len(entries) == 0 {
				t.Fatalf("expected at least 1 receipt, got %v err=%v", entries, err)
			}
			var receipt contract.Receipt
			for _, en := range entries {
				rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", en.Name())) //nolint:gosec // temp receipt
				if err != nil {
					t.Fatalf("read receipt: %v", err)
				}
				var cand contract.Receipt
				if err := json.Unmarshal(rawReceipt, &cand); err == nil && cand.Outcome == contract.OutcomeVerified && len(cand.Changes) > 0 {
					receipt = cand
				}
			}
			if receipt.RunID == "" {
				t.Fatalf("did not find verified receipt with changes")
			}
			rtx := &revertTx{root: fsRoot, declared: map[string]bool{}, failPath: configRel}
			for _, p := range desc.OwnedPaths {
				rtx.declared[p] = true
			}
			beforeCreateCalls := fh.createCalls
			beforeDetectCalls := fh.detectCalls

			if err := snapshots.New(fh).Revert(ctx, rtx, receipt); err == nil {
				t.Fatalf("expected injected revert interruption")
			}
			rtx.failPath = ""
			if err := snapshots.New(fh).Revert(ctx, rtx, receipt); err != nil {
				t.Fatalf("resumed Revert: %v", err)
			}
			if fh.createCalls != beforeCreateCalls || fh.detectCalls != beforeDetectCalls {
				t.Fatalf("AC-1 violated: Revert invoked snapshot backend (create=%d->%d, detect=%d->%d)", beforeCreateCalls, fh.createCalls, beforeDetectCalls, fh.detectCalls)
			}
			if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %s removed on Revert, got err=%v", configPath, err)
			}
			if err := snapshots.New(fh).Revert(ctx, rtx, receipt); err != nil {
				t.Fatalf("idempotent repeat Revert: %v", err)
			}
		})
	}
}
