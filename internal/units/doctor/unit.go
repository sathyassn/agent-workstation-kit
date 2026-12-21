package doctor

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
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Check names reported by Verify.
const (
	CheckReport = "doctor.full_report"
	CheckExport = "doctor.public_export"
	CheckDrift  = "doctor.drift"
)

const (
	filePerm       fs.FileMode = 0o600
	fullModeMask   fs.FileMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	maxCachedPlans int         = 32

	defaultLinuxReportPath  = "/var/log/agent-workstation-kit/doctor/latest.json"
	defaultDarwinReportPath = "/Library/Logs/agent-workstation-kit/doctor/latest.json"
	defaultLinuxExportPath  = "/var/lib/agent-workstation-kit/export/doctor-latest.json"
	defaultDarwinExportPath = "/Library/Application Support/agent-workstation-kit/export/doctor-latest.json"
)

// HostAuditSnapshot is the read-only live audit data collected by AuditProvider.
type HostAuditSnapshot struct {
	OSName        string
	Now           time.Time
	OSEndOfLife   time.Time
	Drifts        []UnitDrift
	Policy        ObservedPolicy
	Memory        MemoryHealthInput
	Health        HostHealthInput
	ExtraNotes    []string
	HostPrivateID string
}

// AuditProvider collects live read-only host audit data from verified receipts
// and host probes. When nil on OSHost, CollectHostAudit fails closed with
// ErrProviderNotWired.
type AuditProvider interface {
	CollectHostAudit(ctx context.Context, cfg Config) (HostAuditSnapshot, error)
}

// FullReport is the root-only 0600 JSON report written to the root log folder
// (EPC-022 AC-7). Secret patterns are masked before writing.
type FullReport struct {
	SchemaVersion  int             `json:"schema_version"`
	Unit           contract.UnitID `json:"unit"`
	OS             string          `json:"os"`
	Drifts         []UnitDrift     `json:"drifts"`
	Lifecycle      LifecycleResult `json:"lifecycle"`
	PolicyFindings []PolicyFinding `json:"policy_findings"`
	MemoryFindings []HealthFinding `json:"memory_findings"`
	HealthFindings []HealthFinding `json:"health_findings"`
	Notes          []string        `json:"notes,omitempty"`
}

// PublicExportSummary is the redacted 0600 JSON summary written to the public
// export path (EPC-022 AC-7). It omits host-private detail notes and points to
// the root log path.
type PublicExportSummary struct {
	SchemaVersion int             `json:"schema_version"`
	Unit          contract.UnitID `json:"unit"`
	OS            string          `json:"os"`
	Passed        bool            `json:"passed"`
	DriftCount    int             `json:"drift_count"`
	DriftedUnits  []string        `json:"drifted_units"`
	WarningCount  int             `json:"warning_count"`
	FailureCount  int             `json:"failure_count"`
	Lifecycle     LifecycleResult `json:"lifecycle"`
	FullLogPath   string          `json:"full_log_path"`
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

// Host abstracts OS filesystem, root path trust, and read-only audit collection.
type Host interface {
	OS() string
	FullReportPath() string
	ExportPath() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	VerifyRootPathTrust(ctx context.Context, path string) error
	CollectHostAudit(ctx context.Context, cfg Config) (HostAuditSnapshot, error)
}

// BackupReader is the unit-local optional backup-lookup interface matching the
// engine/contract backup reader shape without introducing an internal/engine
// import cycle.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// BackupMetaReader is the unit-local optional metadata-lookup interface
// returning standard fs.FileMode and contract.Owner values without introducing
// an internal/engine import cycle.
type BackupMetaReader interface {
	BackupMeta(ref contract.BackupRef) (fs.FileMode, contract.Owner, bool)
}

// OSHost is the default Host backed by the local OS.
type OSHost struct {
	goos       string
	reportPath string
	exportPath string
	provider   AuditProvider
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithOS overrides the reported operating system ("linux" or "darwin").
func WithOS(goos string) OSHostOption { return func(h *OSHost) { h.goos = goos } }

// WithReportPath overrides the default root log report path.
func WithReportPath(p string) OSHostOption { return func(h *OSHost) { h.reportPath = p } }

// WithExportPath overrides the default public export summary path.
func WithExportPath(p string) OSHostOption { return func(h *OSHost) { h.exportPath = p } }

// WithAuditProvider wires the read-only host audit collector. When unset,
// CollectHostAudit fails closed with ErrProviderNotWired.
func WithAuditProvider(p AuditProvider) OSHostOption {
	return func(h *OSHost) { h.provider = p }
}

// NewOSHost constructs an OSHost with OS-appropriate root log and export paths.
func NewOSHost(opts ...OSHostOption) *OSHost {
	h := &OSHost{goos: runtime.GOOS}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	if h.reportPath == "" {
		if h.goos == osDarwin {
			h.reportPath = defaultDarwinReportPath
		} else {
			h.reportPath = defaultLinuxReportPath
		}
	}
	if h.exportPath == "" {
		if h.goos == osDarwin {
			h.exportPath = defaultDarwinExportPath
		} else {
			h.exportPath = defaultLinuxExportPath
		}
	}
	return h
}

// OS returns the target operating system.
func (h *OSHost) OS() string { return h.goos }

// FullReportPath returns the root-only full report path.
func (h *OSHost) FullReportPath() string { return h.reportPath }

// ExportPath returns the redacted public export summary path.
func (h *OSHost) ExportPath() string { return h.exportPath }

// Owner returns UID 0 / GID 0 because doctor runs as ScopeRoot on both OSes.
func (h *OSHost) Owner(ctx context.Context) (contract.Owner, error) {
	if err := ctx.Err(); err != nil {
		return contract.Owner{}, fmt.Errorf("owner: %w", err)
	}
	return contract.Owner{UID: 0, GID: 0}, nil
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
	data, err := os.ReadFile(path) //nolint:gosec // owned doctor report/export path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

// VerifyRootPathTrust checks that every existing ancestor directory of path is
// a non-symlink directory owned by root (uid == 0). System parent directories
// above the kit-owned folder (such as stock /var/log 0775 root:syslog or
// /Library/Logs 0775 root:admin) may be group-writable but must never be
// world-writable (0002). The kit-owned directory itself (filepath.Dir(path))
// enforces strict non-group/world-writable permissions (0022 == 0).
func (h *OSHost) VerifyRootPathTrust(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("verify root path trust %s: %w", path, err)
	}
	return verifyPathTrustPolicy(path, 0)
}

func verifyPathTrustPolicy(path string, requiredUID int) error {
	return verifyPathTrustPolicyFrom(path, "/", requiredUID)
}

func verifyPathTrustPolicyFrom(path, startDir string, requiredUID int) error {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("%w: %s is not absolute", ErrUntrustedPath, path)
	}
	kitDir := filepath.Dir(clean)
	start := filepath.Clean(startDir)
	rel, err := filepath.Rel(start, kitDir)
	if err != nil || strings.HasPrefix(rel, "..") {
		start = "/"
		rel = strings.TrimPrefix(kitDir, "/")
	}
	parts := strings.Split(rel, string(filepath.Separator))
	cur := start
	for _, part := range parts {
		if err := checkDirTrust(cur, requiredUID, cur == kitDir); err != nil {
			return err
		}
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
	}
	return checkDirTrust(cur, requiredUID, true)
}

func checkDirTrust(dir string, requiredUID int, strictGroup bool) error {
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("%w: lstat %s: %w", ErrUntrustedPath, dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: directory %s must not be a symlink", ErrUntrustedPath, dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrUntrustedPath, dir)
	}
	perm := info.Mode().Perm()
	if strictGroup {
		if perm&0o022 != 0 {
			return fmt.Errorf("%w: kit directory %s is group or world writable", ErrUntrustedPath, dir)
		}
	} else if perm&0o002 != 0 {
		return fmt.Errorf("%w: ancestor directory %s is world writable", ErrUntrustedPath, dir)
	}
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok || sys == nil {
		return fmt.Errorf("%w: directory %s missing owner metadata", ErrUntrustedPath, dir)
	}
	if int(sys.Uid) != 0 && (requiredUID == 0 || int(sys.Uid) != requiredUID) {
		return fmt.Errorf("%w: directory %s owner uid=%d not permitted", ErrUntrustedPath, dir, sys.Uid)
	}
	return nil
}

// CollectHostAudit delegates to the wired AuditProvider and fails closed with
// ErrProviderNotWired when no provider is configured.
func (h *OSHost) CollectHostAudit(ctx context.Context, cfg Config) (HostAuditSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return HostAuditSnapshot{}, fmt.Errorf("collect host audit: %w", err)
	}
	if h.provider == nil {
		return HostAuditSnapshot{}, fmt.Errorf("%w: wire an AuditProvider before running doctor", ErrProviderNotWired)
	}
	snap, err := h.provider.CollectHostAudit(ctx, cfg)
	if err != nil {
		return HostAuditSnapshot{}, fmt.Errorf("collect host audit: %w", err)
	}
	return snap, nil
}

type planBundle struct {
	cfg          Config
	reportBefore FileState
	exportBefore FileState
	blockers     []string
	changes      []contract.Change
}

// Unit implements contract.Unit for contract.UnitDoctor (EPC-022).
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a doctor Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitDoctor.
func (u *Unit) ID() contract.UnitID { return contract.UnitDoctor }

// Describe returns ScopeRoot metadata matching registry/units.toml.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.host.FullReportPath(), u.host.ExportPath()},
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports whether a passing redacted public export summary exists.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	st, err := u.host.ReadFile(ctx, u.host.ExportPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if !st.Exists || st.Symlink || !st.Regular {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}}, nil
	}
	var sum PublicExportSummary
	if err := json.Unmarshal(st.Data, &sum); err != nil {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}}, nil
	}
	drift := sum.DriftedUnits
	if drift == nil {
		drift = []string{}
	}
	return contract.Status{Unit: u.ID(), Applied: sum.SchemaVersion == reportSchemaVersion && sum.Passed, Drift: drift}, nil
}

// Plan validates config and root path trust without executing side-effecting
// probes. When either parent directory does not exist yet, Plan reports an
// explicit blocker so Plan and engine.Engine.Apply (backupOne) agree.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	cfg, nonDefaults, err := ParseConfig(u.host.OS(), u.host.FullReportPath(), u.host.ExportPath(), in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}

	var blockers []string
	for _, target := range []string{cfg.FullReportPath, cfg.ExportPath} {
		if err := u.host.VerifyRootPathTrust(ctx, target); err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		dir := filepath.Dir(target)
		dirSt, err := u.host.ReadFile(ctx, dir)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if !dirSt.Exists {
			blockers = append(blockers, dir+" directory does not exist (create root-owned 0755/0700 before apply)")
		} else if dirSt.Symlink || !dirSt.IsDir {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a directory", u.ID(), ErrUntrustedPath, dir)
		}
	}
	if blockers == nil {
		blockers = []string{}
	}

	reportBefore, err := u.host.ReadFile(ctx, cfg.FullReportPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if reportBefore.Exists && (reportBefore.Symlink || !reportBefore.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrUntrustedPath, cfg.FullReportPath)
	}
	exportBefore, err := u.host.ReadFile(ctx, cfg.ExportPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if exportBefore.Exists && (exportBefore.Symlink || !exportBefore.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrUntrustedPath, cfg.ExportPath)
	}

	changes := []contract.Change{
		plannedFileChange(cfg.FullReportPath, reportBefore),
		plannedFileChange(cfg.ExportPath, exportBefore),
	}
	b := planBundle{
		cfg:          cfg,
		reportBefore: reportBefore,
		exportBefore: exportBefore,
		blockers:     slices.Clone(blockers),
		changes:      slices.Clone(changes),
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

// CheckPreconditions verifies live host facts for an approved root plan under
// the engine's host and journal locks before Apply mutates the target.
func (u *Unit) CheckPreconditions(ctx context.Context, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() || !slices.Equal(p.Changes, b.changes) {
		return fmt.Errorf("preconditions %s: %w: plan does not match approved change set", u.ID(), ErrPlanDrifted)
	}
	if len(b.blockers) > 0 {
		return fmt.Errorf("preconditions %s: %w: %s", u.ID(), ErrPlanBlocked, strings.Join(b.blockers, "; "))
	}
	for _, pair := range []struct {
		path string
		st   FileState
	}{
		{b.cfg.FullReportPath, b.reportBefore},
		{b.cfg.ExportPath, b.exportBefore},
	} {
		if err := u.host.VerifyRootPathTrust(ctx, pair.path); err != nil {
			return fmt.Errorf("preconditions %s: %w", u.ID(), err)
		}
		if err := verifyPreApplyFile(ctx, u.host, pair.path, pair.st); err != nil {
			return fmt.Errorf("preconditions %s: %w", u.ID(), err)
		}
	}
	return nil
}

// Apply collects read-only host audit data, evaluates drift/EOS/policy/health,
// masks the serialised full report and public export bytes, writes both 0600
// files via tx.WriteFile, and emits a redacted summary event. Apply returns
// nil even when drift is recorded so engine.Engine commits the report on disk;
// drift is surfaced via Verify, Status().Drift, and ReadDriftError (for EPC-003
// CLI exit code 6 wiring).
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
	for _, pair := range []struct {
		path string
		st   FileState
	}{
		{b.cfg.FullReportPath, b.reportBefore},
		{b.cfg.ExportPath, b.exportBefore},
	} {
		if err := u.host.VerifyRootPathTrust(ctx, pair.path); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		if err := verifyPreApplyFile(ctx, u.host, pair.path, pair.st); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}

	snap, err := u.host.CollectHostAudit(ctx, b.cfg)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	fullReport, publicSummary := buildReports(u.ID(), u.host.OS(), b.cfg, snap)

	fullBytes, err := json.MarshalIndent(fullReport, "", "  ")
	if err != nil {
		return fmt.Errorf("apply %s: marshal full report: %w", u.ID(), err)
	}
	fullBytes = []byte(RedactString(string(fullBytes)) + "\n")

	exportBytes, err := json.MarshalIndent(publicSummary, "", "  ")
	if err != nil {
		return fmt.Errorf("apply %s: marshal public export: %w", u.ID(), err)
	}
	exportBytes = []byte(RedactString(string(exportBytes)) + "\n")

	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}
	if err := tx.WriteFile(ctx, b.cfg.FullReportPath, fullBytes, filePerm, owner); err != nil {
		return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.cfg.FullReportPath, err)
	}
	if err := tx.WriteFile(ctx, b.cfg.ExportPath, exportBytes, filePerm, owner); err != nil {
		return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.cfg.ExportPath, err)
	}

	summaryText := RedactString(fmt.Sprintf("doctor summary: passed=%t drifts=%d warnings=%d failures=%d log=%s",
		publicSummary.Passed, publicSummary.DriftCount, publicSummary.WarningCount, publicSummary.FailureCount, b.cfg.FullReportPath))
	tx.Emit(contract.Event{
		Unit: u.ID(),
		Kind: contract.EventOutput,
		Text: summaryText,
	})
	return nil
}

// ReadDriftError reads the committed full report and returns a *DriftError
// (wrapping ErrDriftDetected with ExitCode() == 6) when drift was recorded,
// or nil when no drift is present. EPC-003 CLI uses this to exit 6 after
// engine.Engine commits the report on disk.
func ReadDriftError(ctx context.Context, host Host) error {
	st, err := host.ReadFile(ctx, host.FullReportPath())
	if err != nil {
		return fmt.Errorf("read drift report: %w", err)
	}
	if !st.Exists || st.Symlink || !st.Regular {
		return nil
	}
	var rep FullReport
	if err := json.Unmarshal(st.Data, &rep); err != nil {
		return fmt.Errorf("parse drift report: %w", err)
	}
	if len(rep.Drifts) > 0 {
		return &DriftError{Differences: rep.Drifts}
	}
	return nil
}

// Verify checks root path trust, 0600 permissions, and valid JSON structure on
// both the full root report and the redacted public export summary. Drift
// recorded in a valid report is surfaced in CheckDrift (OK: false) without
// failing OutcomeVerified so engine.Engine preserves the committed report on
// disk (CLI exit-6 mapping uses ReadDriftError / Status().Drift).
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var reportIssues, exportIssues, driftIssues []string

	if err := u.host.VerifyRootPathTrust(ctx, b.cfg.FullReportPath); err != nil {
		reportIssues = append(reportIssues, err.Error())
	} else if st, err := u.host.ReadFile(ctx, b.cfg.FullReportPath); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	} else if !st.Exists || st.Symlink || !st.Regular {
		reportIssues = append(reportIssues, b.cfg.FullReportPath+" missing or not a regular file")
	} else if (st.Mode & fullModeMask) != filePerm {
		reportIssues = append(reportIssues, fmt.Sprintf("%s mode=%#o, want %#o", b.cfg.FullReportPath, st.Mode&fullModeMask, filePerm))
	} else {
		var rep FullReport
		if err := json.Unmarshal(st.Data, &rep); err != nil || rep.SchemaVersion != reportSchemaVersion {
			reportIssues = append(reportIssues, b.cfg.FullReportPath+" invalid report JSON")
		} else if len(rep.Drifts) > 0 {
			driftIssues = append(driftIssues, fmt.Sprintf("%d drift difference(s) recorded", len(rep.Drifts)))
		}
	}

	if err := u.host.VerifyRootPathTrust(ctx, b.cfg.ExportPath); err != nil {
		exportIssues = append(exportIssues, err.Error())
	} else if st, err := u.host.ReadFile(ctx, b.cfg.ExportPath); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	} else if !st.Exists || st.Symlink || !st.Regular {
		exportIssues = append(exportIssues, b.cfg.ExportPath+" missing or not a regular file")
	} else if (st.Mode & fullModeMask) != filePerm {
		exportIssues = append(exportIssues, fmt.Sprintf("%s mode=%#o, want %#o", b.cfg.ExportPath, st.Mode&fullModeMask, filePerm))
	} else {
		var sum PublicExportSummary
		if err := json.Unmarshal(st.Data, &sum); err != nil || sum.SchemaVersion != reportSchemaVersion {
			exportIssues = append(exportIssues, b.cfg.ExportPath+" invalid export JSON")
		} else if sum.DriftCount > 0 {
			driftIssues = append(driftIssues, fmt.Sprintf("public export reports %d drift difference(s)", sum.DriftCount))
		}
	}

	checks := []contract.CheckResult{
		{Name: CheckReport, OK: len(reportIssues) == 0, Detail: detailOrOK(reportIssues)},
		{Name: CheckExport, OK: len(exportIssues) == 0, Detail: detailOrOK(exportIssues)},
		{Name: CheckDrift, OK: len(driftIssues) == 0, Detail: detailOrOK(driftIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(reportIssues) > 0 || len(exportIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates all backups, metadata, and drift BEFORE mutating either
// file and restores or removes both report and export files in reverse order
// (retry-safe if interrupted mid-way).
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	defaultOwner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}
	type backupMeta struct {
		mode  fs.FileMode
		owner contract.Owner
	}
	reader, _ := tx.(BackupReader)
	metaReader, _ := tx.(BackupMetaReader)
	preloaded := make(map[contract.BackupRef][]byte, len(r.Changes))
	preloadedMeta := make(map[contract.BackupRef]backupMeta, len(r.Changes))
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
				if mode, owner, ok := metaReader.BackupMeta(ch.Backup); ok {
					preloadedMeta[ch.Backup] = backupMeta{mode: mode, owner: owner}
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
					if (cur.Mode & fullModeMask) != (meta.mode & fullModeMask) {
						metaMatches = false
					}
					if cur.HasOwner && cur.Owner != meta.owner {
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
				perm = meta.mode & fullModeMask
				targetOwner = meta.owner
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

func buildReports(unitID contract.UnitID, goos string, cfg Config, snap HostAuditSnapshot) (FullReport, PublicExportSummary) {
	choices := AllDriftActions()
	sanitisedDrifts := make([]UnitDrift, 0, len(snap.Drifts))
	driftedUnits := make([]string, 0, len(snap.Drifts))
	seenUnits := make(map[string]bool)
	for _, d := range snap.Drifts {
		sd := UnitDrift{
			Unit:     RedactString(d.Unit),
			Field:    RedactString(d.Field),
			Expected: RedactString(d.Expected),
			Actual:   RedactString(d.Actual),
			Choices:  slices.Clone(choices[:]),
		}
		sanitisedDrifts = append(sanitisedDrifts, sd)
		if !seenUnits[sd.Unit] {
			seenUnits[sd.Unit] = true
			driftedUnits = append(driftedUnits, sd.Unit)
		}
	}
	slices.Sort(driftedUnits)

	now := snap.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	lifecycle := EvaluateOSLifecycle(snap.OSName, now, snap.OSEndOfLife)
	policyFindings := EvaluateDeclaredPolicy(goos, cfg, snap.Policy)
	memoryFindings := EvaluateMemoryHealth(goos, snap.Memory)
	healthFindings := EvaluateHostHealth(snap.Health)

	notes := make([]string, 0, len(snap.ExtraNotes))
	for _, n := range snap.ExtraNotes {
		notes = append(notes, RedactString(n))
	}

	warnCount, failCount := countSeverities(lifecycle, policyFindings, memoryFindings, healthFindings)

	full := FullReport{
		SchemaVersion:  reportSchemaVersion,
		Unit:           unitID,
		OS:             goos,
		Drifts:         sanitisedDrifts,
		Lifecycle:      lifecycle,
		PolicyFindings: policyFindings,
		MemoryFindings: memoryFindings,
		HealthFindings: healthFindings,
		Notes:          notes,
	}
	pub := PublicExportSummary{
		SchemaVersion: reportSchemaVersion,
		Unit:          unitID,
		OS:            goos,
		Passed:        len(sanitisedDrifts) == 0 && failCount == 0,
		DriftCount:    len(sanitisedDrifts),
		DriftedUnits:  driftedUnits,
		WarningCount:  warnCount,
		FailureCount:  failCount,
		Lifecycle:     lifecycle,
		FullLogPath:   cfg.FullReportPath,
	}
	return full, pub
}

func countSeverities(lc LifecycleResult, pf []PolicyFinding, mf, hf []HealthFinding) (warns, fails int) {
	switch lc.Severity {
	case severityWarn:
		warns++
	case severityFail:
		fails++
	}
	for _, f := range pf {
		switch f.Severity {
		case severityWarn:
			warns++
		case severityFail:
			fails++
		}
	}
	for _, f := range mf {
		switch f.Severity {
		case severityWarn:
			warns++
		case severityFail:
			fails++
		}
	}
	for _, f := range hf {
		switch f.Severity {
		case severityWarn:
			warns++
		case severityFail:
			fails++
		}
	}
	return warns, fails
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

func plannedFileChange(target string, before FileState) contract.Change {
	action := contract.ActionCreate
	var beforeDigest contract.Digest
	if before.Exists {
		action = contract.ActionReplace
		beforeDigest = digestBytes(before.Data)
	}
	return contract.Change{
		Target: target,
		Action: action,
		Before: beforeDigest,
		Risk:   contract.RiskLow,
	}
}

func verifyPreApplyFile(ctx context.Context, host Host, path string, planned FileState) error {
	cur, err := host.ReadFile(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || cur.Symlink != planned.Symlink ||
		(cur.Mode&fullModeMask) != (planned.Mode&fullModeMask) ||
		cur.HasOwner != planned.HasOwner || cur.Owner != planned.Owner ||
		!bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

type planDigestPayload struct {
	FullReportPath  string            `json:"full_report_path"`
	AccountTopology string            `json:"account_topology"`
	RemoteDesktop   string            `json:"remote_desktop"`
	DeclaredGrants  []string          `json:"declared_grants"`
	ReportExists    bool              `json:"report_exists"`
	ReportBefore    []byte            `json:"report_before"`
	ExportExists    bool              `json:"export_exists"`
	ExportBefore    []byte            `json:"export_before"`
	Blockers        []string          `json:"blockers"`
	Changes         []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	payload := planDigestPayload{
		FullReportPath:  b.cfg.FullReportPath,
		AccountTopology: b.cfg.AccountTopology,
		RemoteDesktop:   b.cfg.RemoteDesktop,
		DeclaredGrants:  b.cfg.DeclaredGrants,
		ReportExists:    b.reportBefore.Exists,
		ReportBefore:    b.reportBefore.Data,
		ExportExists:    b.exportBefore.Exists,
		ExportBefore:    b.exportBefore.Data,
		Blockers:        b.blockers,
		Changes:         b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("doctor-" + hexSum[:16]), contract.Digest(hexSum)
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
