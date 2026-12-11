package snapshots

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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Check names reported by Verify.
const (
	CheckRecord  = "snapshots.record"
	CheckBackend = "snapshots.backend"
)

const (
	filePerm       fs.FileMode = 0o600
	fullModeMask   fs.FileMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	maxCachedPlans int         = 32
	osLinux                    = "linux"

	cmdTimeout               = 30 * time.Second
	probeTimeout             = 10 * time.Second
	subcmdSnapshot           = "snapshot"
	detailSkippedDisabled    = "snapshots disabled by config"
	detailUnsupportedFS      = "filesystem does not support native snapshots"
	irreversibleSnapshotNote = "filesystem snapshots created by btrfs or zfs are not deleted by revert"
)

func trustedBtrfsPaths() [4]string {
	return [4]string{"/usr/bin/btrfs", "/sbin/btrfs", "/usr/sbin/btrfs", "/bin/btrfs"}
}
func trustedZFSPaths() [3]string     { return [3]string{"/usr/sbin/zfs", "/sbin/zfs", "/usr/bin/zfs"} }
func trustedFindmntPaths() [2]string { return [2]string{"/usr/bin/findmnt", "/bin/findmnt"} }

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

// Host abstracts filesystem and native snapshot backend operations.
type Host interface {
	ConfigPath() string
	OS() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	DetectBackend(ctx context.Context, target string) (Backend, error)
	ResolveZFSDataset(ctx context.Context, target string) (string, error)
	CreateSnapshot(ctx context.Context, tx contract.Tx, backend Backend, cfg Config) (string, error)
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

// OSHost is the default Host backed by the Linux filesystem and trusted tools.
type OSHost struct {
	configPath string
	goos       string
	btrfsPath  string
	zfsPath    string
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithConfigPath overrides /etc/wskit/snapshots.toml.
func WithConfigPath(p string) OSHostOption { return func(h *OSHost) { h.configPath = p } }

// WithOS overrides the reported OS ("linux" or "darwin").
func WithOS(goos string) OSHostOption { return func(h *OSHost) { h.goos = goos } }

// WithBtrfsPath overrides the btrfs executable path (for tests or custom layouts).
func WithBtrfsPath(p string) OSHostOption { return func(h *OSHost) { h.btrfsPath = p } }

// WithZFSPath overrides the zfs executable path (for tests or custom layouts).
func WithZFSPath(p string) OSHostOption { return func(h *OSHost) { h.zfsPath = p } }

// NewOSHost constructs an OSHost with Linux defaults.
func NewOSHost(opts ...OSHostOption) *OSHost {
	h := &OSHost{
		configPath: "/etc/wskit/snapshots.toml",
		goos:       runtime.GOOS,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

// ConfigPath returns /etc/wskit/snapshots.toml (or overridden path).
func (h *OSHost) ConfigPath() string { return h.configPath }

// OS returns the target operating system.
func (h *OSHost) OS() string { return h.goos }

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
	data, err := os.ReadFile(path) //nolint:gosec // owned snapshots record path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

func resolveTrusted(candidates []string, name string) (string, error) {
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("trusted %s executable not found", name)
}

func runProbeTrusted(ctx context.Context, bin string, args ...string) ([]byte, error) {
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(pctx, bin, args...) //nolint:gosec // trusted absolute read-only probe executable
	cmd.Env = []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"LC_ALL=C",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s %v: %w", filepath.Base(bin), args, err)
	}
	return out, nil
}

func runViaTx(ctx context.Context, tx contract.Tx, argv []string) error {
	res, err := tx.Run(ctx, contract.Command{
		Argv:    argv,
		Timeout: cmdTimeout,
	})
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(argv[0]), err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%s exited %d", filepath.Base(argv[0]), res.ExitCode)
	}
	return nil
}

// ResolveZFSDataset probes the backing ZFS dataset for mount target using
// read-only findmnt -n -o SOURCE during Plan.
func (h *OSHost) ResolveZFSDataset(ctx context.Context, target string) (string, error) {
	if h.goos != osLinux {
		return "", fmt.Errorf("zfs dataset resolution requires linux, got %s", h.goos)
	}
	fpaths := trustedFindmntPaths()
	fbin, err := resolveTrusted(fpaths[:], "findmnt")
	if err != nil {
		return "", err
	}
	out, err := runProbeTrusted(ctx, fbin, "-n", "-o", "SOURCE", "--target", target)
	if err != nil {
		return "", fmt.Errorf("derive zfs dataset for %s: %w", target, err)
	}
	dataset := strings.TrimSpace(string(out))
	if dataset == "" || !zfsDatasetPattern.MatchString(dataset) {
		return "", fmt.Errorf("invalid derived zfs dataset %q for %s", dataset, target)
	}
	return dataset, nil
}

// DetectBackend probes the filesystem type at target using trusted findmnt.
// Non-Linux hosts and unsupported filesystems return BackendNone cleanly.
func (h *OSHost) DetectBackend(ctx context.Context, target string) (Backend, error) {
	if h.goos != osLinux {
		return BackendNone, nil
	}
	paths := trustedFindmntPaths()
	bin, err := resolveTrusted(paths[:], "findmnt")
	if err != nil {
		return BackendNone, nil
	}
	out, err := runProbeTrusted(ctx, bin, "-n", "-o", "FSTYPE", "--target", target)
	if err != nil {
		return BackendNone, nil
	}
	switch strings.ToLower(strings.TrimSpace(string(out))) {
	case "btrfs":
		return BackendBtrfs, nil
	case "zfs":
		return BackendZFS, nil
	default:
		return BackendNone, nil
	}
}

// CreateSnapshot invokes only btrfs or zfs snapshot creation through tx.Run
// containment. For ZFS, cfg.ZFSDataset must already be resolved during Plan
// (either from snapshots.zfs_dataset or read-only ResolveZFSDataset).
func (h *OSHost) CreateSnapshot(ctx context.Context, tx contract.Tx, backend Backend, cfg Config) (string, error) {
	switch backend {
	case BackendBtrfs:
		bin := h.btrfsPath
		if bin == "" {
			paths := trustedBtrfsPaths()
			var err error
			bin, err = resolveTrusted(paths[:], "btrfs")
			if err != nil {
				return "", err
			}
		}
		dest := filepath.Join(cfg.DestDir, "wskit-"+cfg.Label)
		if _, err := os.Lstat(dest); err == nil {
			return dest, nil
		}
		if err := runViaTx(ctx, tx, []string{bin, "subvolume", subcmdSnapshot, "-r", "--", cfg.Target, dest}); err != nil {
			return "", err
		}
		return dest, nil
	case BackendZFS:
		bin := h.zfsPath
		if bin == "" {
			paths := trustedZFSPaths()
			var err error
			bin, err = resolveTrusted(paths[:], "zfs")
			if err != nil {
				return "", err
			}
		}
		if cfg.ZFSDataset == "" {
			return "", fmt.Errorf("missing resolved zfs dataset for %s", cfg.Target)
		}
		ref := cfg.ZFSDataset + "@wskit-" + cfg.Label
		if err := runViaTx(ctx, tx, []string{bin, subcmdSnapshot, "--", ref}); err != nil {
			return "", err
		}
		return ref, nil
	case BackendAuto, BackendOff, BackendNone:
		return "", fmt.Errorf("snapshot backend %q does not support creation", backend)
	default:
		return "", fmt.Errorf("unsupported snapshot backend %q", backend)
	}
}

type planBundle struct {
	cfg                Config
	resolvedBackend    Backend
	resolvedZFSDataset string
	alreadyTaken       bool
	configPath         string
	configBefore       FileState
	prevRecord         Record
	previewAfter       []byte
	blockers           []string
	cannotUndo         []string
	changes            []contract.Change
}

// Unit implements contract.Unit for contract.UnitSnapshots (EPC-020).
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a snapshots Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitSnapshots.
func (u *Unit) ID() contract.UnitID { return contract.UnitSnapshots }

// Describe returns static metadata and owned record path.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitBaseline},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.host.ConfigPath()},
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{irreversibleSnapshotNote},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports whether /etc/wskit/snapshots.toml exists on the host.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	st, err := u.host.ReadFile(ctx, u.host.ConfigPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	return contract.Status{Unit: u.ID(), Applied: st.Exists && st.Regular && !st.Symlink, Drift: []string{}}, nil
}

// Plan validates snapshot settings, detects the filesystem backend, and
// previews the record update. Unsupported filesystems never fail Plan.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	cfg, nonDefaults, err := ParseConfig(in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}

	configPath := u.host.ConfigPath()
	blockers := []string{}
	configDir := filepath.Dir(configPath)
	dirSt, err := u.host.ReadFile(ctx, configDir)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if !dirSt.Exists {
		blockers = append(blockers, configDir+" directory does not exist")
	} else if dirSt.Symlink || !dirSt.IsDir {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a directory", u.ID(), ErrInvalidConfig, configDir)
	}

	configBefore, err := u.host.ReadFile(ctx, configPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if configBefore.Exists && (configBefore.Symlink || !configBefore.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, configPath)
	}
	prevRec, err := ParseRecord(configBefore.Data)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	resolved := cfg.Backend
	if resolved == BackendAuto {
		detected, dErr := u.host.DetectBackend(ctx, cfg.Target)
		if dErr != nil {
			resolved = BackendNone
		} else {
			resolved = detected
		}
	}

	resolvedZFSDataset := cfg.ZFSDataset
	if resolved == BackendZFS && resolvedZFSDataset == "" {
		if ds, dsErr := u.host.ResolveZFSDataset(ctx, cfg.Target); dsErr == nil && ds != "" {
			resolvedZFSDataset = ds
		}
	}

	alreadyTaken := hasTakenEntry(prevRec.Entries, cfg.Label, cfg.Target)

	var previewAfter []byte
	cannotUndo := []string{}
	if alreadyTaken {
		previewAfter = configBefore.Data
	} else {
		plannedEntry := Entry{
			Label:   cfg.Label,
			Backend: resolved,
			Target:  cfg.Target,
			Status:  StatusTaken,
		}
		switch resolved {
		case BackendOff:
			plannedEntry.Status = StatusSkipped
			plannedEntry.Detail = detailSkippedDisabled
		case BackendNone:
			plannedEntry.Status = StatusUnsupported
			plannedEntry.Detail = detailUnsupportedFS
		case BackendBtrfs:
			plannedEntry.Ref = filepath.Join(cfg.DestDir, "wskit-"+cfg.Label)
			cannotUndo = append(cannotUndo, fmt.Sprintf("%s snapshot %q (%s) is not deleted by revert", resolved, cfg.Label, plannedEntry.Ref))
		case BackendZFS:
			if resolvedZFSDataset != "" {
				plannedEntry.Ref = resolvedZFSDataset + "@wskit-" + cfg.Label
				cannotUndo = append(cannotUndo, fmt.Sprintf("%s snapshot %q (%s) is not deleted by revert", resolved, cfg.Label, plannedEntry.Ref))
			} else {
				cannotUndo = append(cannotUndo, fmt.Sprintf("%s snapshot %q is not deleted by revert", resolved, cfg.Label))
			}
		case BackendAuto:
			plannedEntry.Status = StatusUnsupported
		}

		previewEntries := append(slices.Clone(prevRec.Entries), plannedEntry)
		previewAfter = RenderRecord(Record{
			SchemaVersion: recordSchemaVersion,
			Backend:       resolved,
			Target:        cfg.Target,
			DestDir:       cfg.DestDir,
			MaxKeep:       cfg.MaxKeep,
			Entries:       previewEntries,
		})
	}

	changes := []contract.Change{fileChange(configPath, configBefore, previewAfter)}
	b := planBundle{
		cfg:                cfg,
		resolvedBackend:    resolved,
		resolvedZFSDataset: resolvedZFSDataset,
		alreadyTaken:       alreadyTaken,
		configPath:         configPath,
		configBefore:       configBefore,
		prevRecord:         prevRec,
		previewAfter:       previewAfter,
		blockers:           slices.Clone(blockers),
		cannotUndo:         slices.Clone(cannotUndo),
		changes:            slices.Clone(changes),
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
		CannotUndo:  cannotUndo,
	}, nil
}

// Apply takes a best-effort snapshot when supported and writes the snapshot
// record. Per EPC-020 AC-1, unsupported filesystems and snapshot backend errors
// are recorded and emitted as events without ever failing Apply or changing the
// exit code.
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
	if err := verifyPreApplyFile(ctx, u.host, b.configPath, b.configBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if b.alreadyTaken {
		tx.Emit(contract.Event{
			Unit: u.ID(),
			Kind: contract.EventOutput,
			Text: fmt.Sprintf("Snapshot %q on %s is already recorded; skipping duplicate creation.", b.cfg.Label, b.cfg.Target),
		})
		return nil
	}

	entry := Entry{
		Label:   b.cfg.Label,
		Backend: b.resolvedBackend,
		Target:  b.cfg.Target,
	}
	switch b.resolvedBackend {
	case BackendOff:
		entry.Status = StatusSkipped
		entry.Detail = detailSkippedDisabled
		tx.Emit(contract.Event{Unit: u.ID(), Kind: contract.EventOutput, Text: "Snapshots skipped (snapshots.backend=off)."})
	case BackendNone:
		entry.Status = StatusUnsupported
		entry.Detail = detailUnsupportedFS
		tx.Emit(contract.Event{Unit: u.ID(), Kind: contract.EventOutput, Text: fmt.Sprintf("Snapshots unsupported on %s; continuing without snapshot.", b.cfg.Target)})
	case BackendBtrfs, BackendZFS:
		applyCfg := b.cfg
		applyCfg.ZFSDataset = b.resolvedZFSDataset
		ref, sErr := u.host.CreateSnapshot(ctx, tx, b.resolvedBackend, applyCfg)
		if sErr != nil {
			// AC-1: snapshot failures NEVER fail Apply or change exit code.
			entry.Status = StatusFailed
			entry.Detail = sErr.Error()
			tx.Emit(contract.Event{Unit: u.ID(), Kind: contract.EventWarning, Text: fmt.Sprintf("Best-effort %s snapshot %q failed (continuing): %v", b.resolvedBackend, b.cfg.Label, sErr)})
		} else {
			entry.Status = StatusTaken
			entry.Ref = ref
			tx.Emit(contract.Event{Unit: u.ID(), Kind: contract.EventOutput, Text: fmt.Sprintf("Created %s snapshot %q (%s).", b.resolvedBackend, b.cfg.Label, ref)})
		}
	case BackendAuto:
		entry.Status = StatusUnsupported
		entry.Detail = "backend unresolved"
	}

	finalRecord := RenderRecord(Record{
		SchemaVersion: recordSchemaVersion,
		Backend:       b.resolvedBackend,
		Target:        b.cfg.Target,
		DestDir:       b.cfg.DestDir,
		MaxKeep:       b.cfg.MaxKeep,
		Entries:       append(slices.Clone(b.prevRecord.Entries), entry),
	})

	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}
	perm := filePerm
	if b.configBefore.Exists {
		perm = b.configBefore.Mode & fullModeMask
	}
	if err := tx.WriteFile(ctx, b.configPath, finalRecord, perm, owner); err != nil {
		return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.configPath, err)
	}
	return nil
}

// Verify checks that /etc/wskit/snapshots.toml exists and records the applied
// label and backend cleanly. Per EPC-020 AC-1, snapshot backend outcomes
// (taken, skipped, unsupported, failed) never fail Verify or change exit code.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var recordIssues []string
	backendDetail := "ok"
	st, err := u.host.ReadFile(ctx, b.configPath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !st.Exists || st.Symlink || !st.Regular {
		recordIssues = append(recordIssues, b.configPath+" missing or not a regular file")
	} else {
		rec, pErr := ParseRecord(st.Data)
		switch {
		case pErr != nil:
			recordIssues = append(recordIssues, pErr.Error())
		case len(rec.Entries) == 0:
			recordIssues = append(recordIssues, "snapshots record has no entries")
		default:
			last := rec.Entries[len(rec.Entries)-1]
			if last.Label != b.cfg.Label || last.Target != b.cfg.Target {
				recordIssues = append(recordIssues, fmt.Sprintf("latest entry (%s, %s) does not match plan (%s, %s)", last.Label, last.Target, b.cfg.Label, b.cfg.Target))
			} else {
				backendDetail = fmt.Sprintf("status=%s backend=%s", last.Status, last.Backend)
			}
		}
	}

	checks := []contract.CheckResult{
		{Name: CheckRecord, OK: len(recordIssues) == 0, Detail: detailOrOK(recordIssues)},
		{Name: CheckBackend, OK: true, Detail: backendDetail},
	}
	outcome := contract.OutcomeVerified
	if len(recordIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert restores or removes /etc/wskit/snapshots.toml with pre-validated
// backups and metadata. Per EPC-020 AC-1, Revert never depends on filesystem
// snapshots and never invokes any snapshot tool.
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
	ConfigPath         string            `json:"config_path"`
	ConfigExists       bool              `json:"config_exists"`
	ConfigBefore       []byte            `json:"config_before"`
	PreviewAfter       []byte            `json:"preview_after"`
	ResolvedBackend    Backend           `json:"resolved_backend"`
	ResolvedZFSDataset string            `json:"resolved_zfs_dataset"`
	Blockers           []string          `json:"blockers"`
	Changes            []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	payload := planDigestPayload{
		ConfigPath:         b.configPath,
		ConfigExists:       b.configBefore.Exists,
		ConfigBefore:       b.configBefore.Data,
		PreviewAfter:       b.previewAfter,
		ResolvedBackend:    b.resolvedBackend,
		ResolvedZFSDataset: b.resolvedZFSDataset,
		Blockers:           b.blockers,
		Changes:            b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("snapshots-" + hexSum[:16]), contract.Digest(hexSum)
}

func digestBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func hasTakenEntry(entries []Entry, label, target string) bool {
	for _, e := range entries {
		if e.Label == label && e.Target == target && e.Status == StatusTaken {
			return true
		}
	}
	return false
}

func detailOrOK(issues []string) string {
	if len(issues) == 0 {
		return "ok"
	}
	return strings.Join(issues, "; ")
}
