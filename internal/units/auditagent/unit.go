package auditagent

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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Check names reported by Verify.
const (
	CheckAccount = "audit_agent.account"
	CheckExport  = "audit_agent.export"
	CheckSummary = "audit_agent.summary"
)

const (
	filePerm       fs.FileMode = 0o600
	dirPerm        fs.FileMode = 0o700
	fullModeMask   fs.FileMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	maxCachedPlans int         = 32
)

// DependencyVerifier verifies an upstream S8b agent-scope unit (shell, tools,
// agent-settings, mcp) via its live unit verifier or receipt store.
type DependencyVerifier interface {
	VerifyUnit(ctx context.Context, unit contract.UnitID) (contract.CheckResult, error)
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

// Host abstracts OS filesystem, current account, path trust, and S8b agent
// check execution.
type Host interface {
	OS() string
	CurrentUser(ctx context.Context) (string, contract.Owner, error)
	DefaultExportPath() (string, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	VerifyPathTrust(ctx context.Context, path string) error
	EnsureDir(ctx context.Context, dir string, perm fs.FileMode) error
	RunAgentChecks(ctx context.Context, cfg Config) ([]contract.CheckResult, error)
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

// OSHost is the default Host backed by the local OS and agent home directory.
type OSHost struct {
	goos              string
	defaultExportPath string
	verifier          DependencyVerifier
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithOS overrides the reported operating system ("linux" or "darwin").
func WithOS(goos string) OSHostOption { return func(h *OSHost) { h.goos = goos } }

// WithDefaultExportPath overrides ~/.local/share/wskit/audit-agent/latest.json.
func WithDefaultExportPath(p string) OSHostOption {
	return func(h *OSHost) { h.defaultExportPath = p }
}

// WithDependencyVerifier wires the upstream S8b dependency unit verifier.
// When unset, RunAgentChecks fails closed for every required check.
func WithDependencyVerifier(v DependencyVerifier) OSHostOption {
	return func(h *OSHost) { h.verifier = v }
}

// NewOSHost constructs an OSHost with user-scope defaults.
func NewOSHost(opts ...OSHostOption) (*OSHost, error) {
	h := &OSHost{goos: runtime.GOOS}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	if h.defaultExportPath == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return nil, fmt.Errorf("resolve user home dir: %w", err)
		}
		h.defaultExportPath = filepath.Join(home, ".local", "share", "wskit", "audit-agent", "latest.json")
	}
	return h, nil
}

// OS returns the target operating system.
func (h *OSHost) OS() string { return h.goos }

// DefaultExportPath returns the configured or default public export path.
func (h *OSHost) DefaultExportPath() (string, error) {
	if h.defaultExportPath == "" {
		return "", fmt.Errorf("%w: empty default export path", ErrInvalidConfig)
	}
	return h.defaultExportPath, nil
}

// CurrentUser returns the executing user's username and numeric UID/GID.
func (h *OSHost) CurrentUser(ctx context.Context) (string, contract.Owner, error) {
	if err := ctx.Err(); err != nil {
		return "", contract.Owner{}, fmt.Errorf("current user: %w", err)
	}
	u, err := user.Current()
	if err != nil {
		return "", contract.Owner{}, fmt.Errorf("current user: %w", err)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return "", contract.Owner{}, fmt.Errorf("parse uid %q: %w", u.Uid, err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return "", contract.Owner{}, fmt.Errorf("parse gid %q: %w", u.Gid, err)
	}
	return u.Username, contract.Owner{UID: uid, GID: gid}, nil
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
	data, err := os.ReadFile(path) //nolint:gosec // owned agent export path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

// VerifyPathTrust checks that every existing ancestor directory of path is
// non-symlink, not group/world-writable, and owned by root or the current user.
func (h *OSHost) VerifyPathTrust(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("verify path trust %s: %w", path, err)
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("%w: %s is not absolute", ErrUntrustedPath, path)
	}
	curUID := os.Getuid()
	dir := filepath.Dir(clean)
	parts := strings.Split(strings.TrimPrefix(dir, "/"), string(filepath.Separator))
	cur := "/"
	for _, part := range parts {
		if err := checkTrustedDir(cur, curUID); err != nil {
			return err
		}
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
	}
	return checkTrustedDir(cur, curUID)
}

func checkTrustedDir(dir string, curUID int) error {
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
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: directory %s is group or world writable", ErrUntrustedPath, dir)
	}
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (int(sys.Uid) != 0 && int(sys.Uid) != curUID) {
		return fmt.Errorf("%w: directory %s owner uid=%d not permitted", ErrUntrustedPath, dir, sys.Uid)
	}
	return nil
}

// EnsureDir creates dir (and missing parent directories) with perm after
// checking that all existing ancestors are trusted non-symlink directories.
func (h *OSHost) EnsureDir(ctx context.Context, dir string, perm fs.FileMode) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("ensure dir %s: %w", dir, err)
	}
	clean := filepath.Clean(dir)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("%w: %s is not absolute", ErrUntrustedPath, dir)
	}
	curUID := os.Getuid()
	parts := strings.Split(strings.TrimPrefix(clean, "/"), string(filepath.Separator))
	cur := "/"
	for _, part := range parts {
		if err := checkTrustedDir(cur, curUID); err != nil {
			return err
		}
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: lstat %s: %w", ErrUntrustedPath, cur, err)
			}
			if mkErr := os.Mkdir(cur, perm); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return fmt.Errorf("mkdir %s: %w", cur, mkErr)
			}
			info, err = os.Lstat(cur)
			if err != nil {
				return fmt.Errorf("%w: lstat created %s: %w", ErrUntrustedPath, cur, err)
			}
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("%w: %s is not a trusted directory", ErrUntrustedPath, cur)
		}
		if err := checkTrustedDir(cur, curUID); err != nil {
			return err
		}
	}
	return nil
}

// RunAgentChecks verifies required upstream S8b units via the wired
// DependencyVerifier. When no verifier is wired, it fails closed and reports
// every required check as unverified (never passing on bare file existence).
func (h *OSHost) RunAgentChecks(ctx context.Context, cfg Config) ([]contract.CheckResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("run agent checks: %w", err)
	}
	results := make([]contract.CheckResult, 0, len(cfg.RequireChecks))
	for _, checkName := range cfg.RequireChecks {
		unitID, ok := unitIDForCheck(checkName)
		if !ok {
			results = append(results, contract.CheckResult{Name: contract.CheckName(checkName), OK: false, Detail: "unknown check"})
			continue
		}
		if h.verifier == nil {
			results = append(results, contract.CheckResult{
				Name:   contract.CheckName(checkName),
				OK:     false,
				Detail: "dependency unit verifier not wired (unverified)",
			})
			continue
		}
		res, err := h.verifier.VerifyUnit(ctx, unitID)
		if err != nil {
			return nil, fmt.Errorf("verify dependency %s: %w", unitID, err)
		}
		res.Name = contract.CheckName(checkName)
		results = append(results, res)
	}
	return results, nil
}

func unitIDForCheck(checkName string) (contract.UnitID, bool) {
	switch checkName {
	case checkShell:
		return contract.UnitShell, true
	case checkTools:
		return contract.UnitTools, true
	case checkAgentSettings:
		return contract.UnitAgentSettings, true
	case checkMCP:
		return contract.UnitMCP, true
	default:
		return "", false
	}
}

// ReadAgentAuditSummary reads the redacted, non-authoritative agent-account
// summary JSON at exportPath. Agent-owned files are never authority for root
// steps or stable tagging (root EPC-023 verifies receipts live).
func ReadAgentAuditSummary(ctx context.Context, host Host, exportPath string) (SummaryRecord, bool, error) {
	if err := host.VerifyPathTrust(ctx, exportPath); err != nil {
		return SummaryRecord{}, false, fmt.Errorf("read summary: %w", err)
	}
	st, err := host.ReadFile(ctx, exportPath)
	if err != nil {
		return SummaryRecord{}, false, fmt.Errorf("read summary: %w", err)
	}
	if !st.Exists || st.Symlink || !st.Regular {
		return SummaryRecord{}, false, nil
	}
	var rec SummaryRecord
	if err := json.Unmarshal(st.Data, &rec); err != nil {
		return SummaryRecord{}, false, nil
	}
	if rec.SchemaVersion != summarySchemaVersion || rec.Unit != contract.UnitAuditAgent {
		return SummaryRecord{}, false, nil
	}
	return rec, true, nil
}

type planBundle struct {
	cfg          Config
	account      string
	owner        contract.Owner
	exportPath   string
	exportBefore FileState
	blockers     []string
	changes      []contract.Change
}

// Unit implements contract.Unit for contract.UnitAuditAgent (EPC-022).
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs an audit-agent Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitAuditAgent.
func (u *Unit) ID() contract.UnitID { return contract.UnitAuditAgent }

// Describe returns ScopeUser metadata matching registry/units.toml.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	exportPath, err := u.host.DefaultExportPath()
	if err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	return contract.Description{
		Unit:  u.ID(),
		Scope: contract.ScopeUser,
		DependsOn: []contract.UnitID{
			contract.UnitShell,
			contract.UnitTools,
			contract.UnitAgentSettings,
			contract.UnitMCP,
		},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{exportPath},
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports whether a passing non-authoritative agent audit summary exists.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	exportPath, err := u.host.DefaultExportPath()
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	rec, ok, err := ReadAgentAuditSummary(ctx, u.host, exportPath)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	return contract.Status{Unit: u.ID(), Applied: ok && rec.Passed, Drift: []string{}}, nil
}

// Plan validates account boundary, path trust, and config without running
// side-effecting agent checks. A missing export parent folder on a fresh
// account is allowed and created safely during Apply.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	defaultExport, err := u.host.DefaultExportPath()
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	cfg, nonDefaults, err := ParseConfig(defaultExport, in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}

	account, owner, err := verifyExecutingAccount(ctx, u.host, cfg)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if err := u.host.VerifyPathTrust(ctx, cfg.ExportPath); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	blockers := []string{}
	exportDir := filepath.Dir(cfg.ExportPath)
	dirSt, err := u.host.ReadFile(ctx, exportDir)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if dirSt.Exists && (dirSt.Symlink || !dirSt.IsDir) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a directory", u.ID(), ErrUntrustedPath, exportDir)
	}

	exportBefore, err := u.host.ReadFile(ctx, cfg.ExportPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if exportBefore.Exists && (exportBefore.Symlink || !exportBefore.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrUntrustedPath, cfg.ExportPath)
	}

	action := contract.ActionCreate
	var beforeDigest contract.Digest
	if exportBefore.Exists {
		action = contract.ActionReplace
		beforeDigest = digestBytes(exportBefore.Data)
	}
	changes := []contract.Change{
		{
			Target: cfg.ExportPath,
			Action: action,
			Before: beforeDigest,
			Risk:   contract.RiskLow,
		},
	}

	b := planBundle{
		cfg:          cfg,
		account:      account,
		owner:        owner,
		exportPath:   cfg.ExportPath,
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

// Apply re-verifies account and path trust, runs all required S8b agent checks,
// writes the redacted public-export JSON atomically via tx.WriteFile, and fails
// closed with ErrAuditFailed if any required check failed (rolling back via engine).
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
	account, owner, err := verifyExecutingAccount(ctx, u.host, b.cfg)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := u.host.VerifyPathTrust(ctx, b.exportPath); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := verifyPreApplyFile(ctx, u.host, b.exportPath, b.exportBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}

	rawChecks, err := u.host.RunAgentChecks(ctx, b.cfg)
	if err != nil {
		return fmt.Errorf("apply %s: run agent checks: %w", u.ID(), err)
	}
	sanitised := make([]contract.CheckResult, 0, len(rawChecks))
	passedByName := make(map[string]bool, len(rawChecks))
	allPassed := true
	for _, c := range rawChecks {
		sc := contract.CheckResult{
			Name:   c.Name,
			OK:     c.OK,
			Detail: RedactDetail(c.Detail),
		}
		sanitised = append(sanitised, sc)
		if c.OK {
			passedByName[string(c.Name)] = true
		} else {
			allPassed = false
		}
	}
	for _, req := range b.cfg.RequireChecks {
		if !passedByName[req] {
			allPassed = false
		}
	}

	rec := SummaryRecord{
		SchemaVersion: summarySchemaVersion,
		Unit:          u.ID(),
		OS:            u.host.OS(),
		Account:       account,
		Passed:        allPassed,
		Checks:        sanitised,
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("apply %s: marshal summary: %w", u.ID(), err)
	}
	data = append(data, '\n')

	if err := u.host.EnsureDir(ctx, filepath.Dir(b.exportPath), dirPerm); err != nil {
		return fmt.Errorf("apply %s: ensure dir: %w", u.ID(), err)
	}
	if err := u.host.VerifyPathTrust(ctx, b.exportPath); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := tx.WriteFile(ctx, b.exportPath, data, filePerm, owner); err != nil {
		return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.exportPath, err)
	}
	if !allPassed {
		return fmt.Errorf("apply %s: %w", u.ID(), ErrAuditFailed)
	}
	return nil
}

// Verify confirms account boundary, redacted export file integrity and mode,
// and that the non-authoritative summary record reports Passed == true.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var acctIssues, exportIssues, summaryIssues []string
	if _, _, err := verifyExecutingAccount(ctx, u.host, b.cfg); err != nil {
		acctIssues = append(acctIssues, err.Error())
	}

	st, err := u.host.ReadFile(ctx, b.exportPath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !st.Exists || st.Symlink || !st.Regular {
		exportIssues = append(exportIssues, b.exportPath+" missing or not a regular file")
	} else if (st.Mode & fullModeMask) != filePerm {
		exportIssues = append(exportIssues, fmt.Sprintf("%s mode=%#o, want %#o", b.exportPath, st.Mode&fullModeMask, filePerm))
	}

	rec, ok, err := ReadAgentAuditSummary(ctx, u.host, b.exportPath)
	if err != nil {
		summaryIssues = append(summaryIssues, err.Error())
	} else if !ok || !rec.Passed {
		summaryIssues = append(summaryIssues, "agent audit summary missing or not passing")
	}

	checks := []contract.CheckResult{
		{Name: CheckAccount, OK: len(acctIssues) == 0, Detail: detailOrOK(acctIssues)},
		{Name: CheckExport, OK: len(exportIssues) == 0, Detail: detailOrOK(exportIssues)},
		{Name: CheckSummary, OK: len(summaryIssues) == 0, Detail: detailOrOK(summaryIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(acctIssues) > 0 || len(exportIssues) > 0 || len(summaryIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates backups and drift BEFORE mutating anything and restores
// or removes the public export summary with recorded mode and owner (retry-safe).
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	_, defaultOwner, err := u.host.CurrentUser(ctx)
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

func verifyExecutingAccount(ctx context.Context, host Host, cfg Config) (string, contract.Owner, error) {
	username, owner, err := host.CurrentUser(ctx)
	if err != nil {
		return "", contract.Owner{}, fmt.Errorf("current user: %w", err)
	}
	if owner.UID == 0 || strings.EqualFold(username, "root") {
		return "", contract.Owner{}, fmt.Errorf("%w: audit-agent must run as the agent account, not root", ErrWrongAccount)
	}
	if cfg.AgentAccount != "" && username != cfg.AgentAccount {
		return "", contract.Owner{}, fmt.Errorf("%w: running as %q, want %q", ErrWrongAccount, username, cfg.AgentAccount)
	}
	return username, owner, nil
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
	Account       string            `json:"account"`
	ExportPath    string            `json:"export_path"`
	ExportExists  bool              `json:"export_exists"`
	ExportBefore  []byte            `json:"export_before"`
	RequireChecks []string          `json:"require_checks"`
	Blockers      []string          `json:"blockers"`
	Changes       []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	payload := planDigestPayload{
		Account:       b.account,
		ExportPath:    b.exportPath,
		ExportExists:  b.exportBefore.Exists,
		ExportBefore:  b.exportBefore.Data,
		RequireChecks: b.cfg.RequireChecks,
		Blockers:      b.blockers,
		Changes:       b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("audit-agent-" + hexSum[:16]), contract.Digest(hexSum)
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
