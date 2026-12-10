package accounts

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

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Check names reported by Verify.
const (
	CheckManifest          = "accounts.state_manifest"
	CheckWorkingAccount    = "accounts.working_account"
	CheckMacOSAuthDisabled = "accounts.macos_auth_disabled"
)

const (
	filePerm       fs.FileMode = 0o600
	maxCachedPlans int         = 32
)

// FileState summarises a target file inspected without following symlinks.
type FileState struct {
	Exists  bool
	Regular bool
	Symlink bool
	Mode    fs.FileMode
	Data    []byte
}

// AccountState describes the observed state of one local OS account.
type AccountState struct {
	Exists           bool
	HomeDir          string
	PasswordDisabled bool
	Groups           []string
}

// AccountManager abstracts OS user/group lifecycle operations so unit tests
// run without root or host account mutation.
type AccountManager interface {
	Lookup(ctx context.Context, name string) (AccountState, error)
	Create(ctx context.Context, name string, disabledPassword bool, groups []string) error
	EnsureGroups(ctx context.Context, name string, groups []string) error
	RemoveGroups(ctx context.Context, name string, groups []string) error
	Delete(ctx context.Context, name string) error
}

// Host abstracts filesystem and local account operations.
type Host interface {
	OS() string
	StateDir() string
	ArchiveDir() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	LookupAccount(ctx context.Context, name string) (AccountState, error)
	CreateAccount(ctx context.Context, name string, disabledPassword bool, groups []string) error
	EnsureGroups(ctx context.Context, name string, groups []string) error
	RemoveGroups(ctx context.Context, name string, groups []string) error
	DeleteAccount(ctx context.Context, name string) error
}

// BackupReader is the optional backup-lookup capability supplied by a revert Tx.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// StateManifest is the durable JSON record written by Apply to accounts-state.json.
type StateManifest struct {
	OS                    string   `json:"os"`
	Topology              Topology `json:"topology"`
	WorkingUser           string   `json:"working_user"`
	AdminUser             string   `json:"admin_user"`
	SignInAccount         string   `json:"signin_account"`
	ExtraGroups           []string `json:"extra_groups"`
	AddedGroups           []string `json:"added_groups"`
	CreatedWorking        bool     `json:"created_working"`
	MacOSDisabledPassword bool     `json:"macos_disabled_password"`
	AdminHandover         string   `json:"admin_handover"`
	PasswordChangeWarning string   `json:"password_change_warning"`
	PasswordSetHandover   string   `json:"password_set_handover"`
}

// CommandRunner executes one OS command (used by OSHost's default native
// account-creation path; injectable for unit tests).
type CommandRunner func(ctx context.Context, argv []string) error

// OSHost is the default Host backed by the local filesystem and an AccountManager.
type OSHost struct {
	osName     string
	stateDir   string
	archiveDir string
	mgr        AccountManager
	cmdRunner  CommandRunner
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithStateDir overrides the directory holding accounts-state.json.
func WithStateDir(dir string) OSHostOption { return func(h *OSHost) { h.stateDir = dir } }

// WithArchiveDir overrides the directory holding home archives.
func WithArchiveDir(dir string) OSHostOption { return func(h *OSHost) { h.archiveDir = dir } }

// WithAccountManager injects the AccountManager implementation.
func WithAccountManager(m AccountManager) OSHostOption { return func(h *OSHost) { h.mgr = m } }

// WithCommandRunner injects the command runner used by OSHost's native
// BuildCreateAccountCommands execution path.
func WithCommandRunner(fn CommandRunner) OSHostOption { return func(h *OSHost) { h.cmdRunner = fn } }

// NewOSHost constructs an OSHost for osName ("linux" or "macos").
func NewOSHost(osName string, opts ...OSHostOption) *OSHost {
	h := &OSHost{
		osName:     osName,
		stateDir:   DefaultStateDir,
		archiveDir: DefaultArchiveDir,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

// OS returns the host operating system name.
func (h *OSHost) OS() string { return h.osName }

// StateDir returns the directory holding accounts-state.json.
func (h *OSHost) StateDir() string { return h.stateDir }

// ArchiveDir returns the directory holding home archives.
func (h *OSHost) ArchiveDir() string { return h.archiveDir }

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
		Mode:    info.Mode().Perm(),
	}
	if !st.Regular || st.Symlink {
		return st, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // owned state manifest path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

// LookupAccount queries the local account state via the configured AccountManager.
func (h *OSHost) LookupAccount(ctx context.Context, name string) (AccountState, error) {
	if h.mgr == nil {
		return AccountState{}, fmt.Errorf("%w: no account manager configured", ErrInvalidConfig)
	}
	st, err := h.mgr.Lookup(ctx, name)
	if err != nil {
		return AccountState{}, fmt.Errorf("lookup account %s: %w", name, err)
	}
	return st, nil
}

// CreateAccount creates a local account via the configured AccountManager, or
// via BuildCreateAccountCommands + the host command runner when no custom
// AccountManager is injected (EPC-014 AC-1).
func (h *OSHost) CreateAccount(ctx context.Context, name string, disabledPassword bool, groups []string) error {
	if h.mgr != nil {
		if err := h.mgr.Create(ctx, name, disabledPassword, groups); err != nil {
			return fmt.Errorf("create account %s: %w", name, err)
		}
		return nil
	}
	cmds, err := BuildCreateAccountCommands(h.osName, name, disabledPassword, groups)
	if err != nil {
		return fmt.Errorf("build create commands for %s: %w", name, err)
	}
	runner := h.cmdRunner
	if runner == nil {
		runner = func(runCtx context.Context, argv []string) error {
			cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...) //nolint:gosec // trusted static system binary from BuildCreateAccountCommands
			if out, runErr := cmd.CombinedOutput(); runErr != nil {
				return fmt.Errorf("%s failed: %w (%s)", argv[0], runErr, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}
	for _, argv := range cmds {
		if err := runner(ctx, argv); err != nil {
			return fmt.Errorf("create account %s (%s): %w", name, argv[0], err)
		}
	}
	return nil
}

// EnsureGroups ensures groups on name via the configured AccountManager.
func (h *OSHost) EnsureGroups(ctx context.Context, name string, groups []string) error {
	if h.mgr == nil {
		return fmt.Errorf("%w: no account manager configured", ErrInvalidConfig)
	}
	if err := h.mgr.EnsureGroups(ctx, name, groups); err != nil {
		return fmt.Errorf("ensure groups on %s: %w", name, err)
	}
	return nil
}

// RemoveGroups removes groups added during Apply via the configured AccountManager.
func (h *OSHost) RemoveGroups(ctx context.Context, name string, groups []string) error {
	if h.mgr == nil {
		return fmt.Errorf("%w: no account manager configured", ErrInvalidConfig)
	}
	if err := h.mgr.RemoveGroups(ctx, name, groups); err != nil {
		return fmt.Errorf("remove groups on %s: %w", name, err)
	}
	return nil
}

// DeleteAccount deletes a local account via the configured AccountManager.
func (h *OSHost) DeleteAccount(ctx context.Context, name string) error {
	if h.mgr == nil {
		return fmt.Errorf("%w: no account manager configured", ErrInvalidConfig)
	}
	if err := h.mgr.Delete(ctx, name); err != nil {
		return fmt.Errorf("delete account %s: %w", name, err)
	}
	return nil
}

type planBundle struct {
	osName         string
	cfg            Config
	manifestPath   string
	manifestData   []byte
	manifestBefore FileState
	workingBefore  AccountState
	createdWorking bool
}

// Unit implements contract.Unit for contract.UnitAccounts (EPC-014).
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs an accounts Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitAccounts.
func (u *Unit) ID() contract.UnitID { return contract.UnitAccounts }

// Describe returns static metadata and owned paths for the accounts unit.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitMachineIdentity},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.manifestPath()},
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports whether accounts-state.json exists on the host.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	st, err := u.host.ReadFile(ctx, u.manifestPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	return contract.Status{Unit: u.ID(), Applied: st.Exists && st.Regular && !st.Symlink, Drift: []string{}}, nil
}

// Plan validates topology and account config, checks state-dir prerequisite,
// probes working account state, and builds the deterministic plan.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	osName := u.host.OS()
	if osName != OSLinux && osName != OSMacOS {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: unsupported os %q", u.ID(), ErrInvalidConfig, osName)
	}
	cfg, nonDefaults, err := ParseConfig(in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}

	blockers := []string{}
	stateDir := u.host.StateDir()
	dirState, err := u.host.ReadFile(ctx, stateDir)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if !dirState.Exists {
		blockers = append(blockers, stateDir+" directory does not exist (create with mode 0700 before apply)")
	} else if dirState.Symlink || dirState.Regular {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a directory", u.ID(), ErrInvalidConfig, stateDir)
	}

	workingBefore, err := u.host.LookupAccount(ctx, cfg.WorkingUser)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	createdWorking := !workingBefore.Exists
	addedGroups := []string{}
	if !createdWorking {
		for _, g := range cfg.ExtraGroups {
			if !slices.Contains(workingBefore.Groups, g) {
				addedGroups = append(addedGroups, g)
			}
		}
	}
	manifest := StateManifest{
		OS:                    osName,
		Topology:              cfg.Topology,
		WorkingUser:           cfg.WorkingUser,
		AdminUser:             cfg.AdminUser,
		SignInAccount:         cfg.SignInAccount,
		ExtraGroups:           slices.Clone(cfg.ExtraGroups),
		AddedGroups:           addedGroups,
		CreatedWorking:        createdWorking,
		MacOSDisabledPassword: osName == OSMacOS,
		AdminHandover:         AdminHandover(osName, cfg.AdminUser, "wskit accounts verify"),
		PasswordChangeWarning: PasswordChangeWarning(osName, cfg.WorkingUser),
		PasswordSetHandover:   PasswordSetHandover(osName, cfg.AdminUser, cfg.WorkingUser),
	}
	if manifest.ExtraGroups == nil {
		manifest.ExtraGroups = []string{}
	}
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: marshal manifest: %w", u.ID(), err)
	}
	manifestData = append(manifestData, '\n')

	manifestPath := u.manifestPath()
	manifestBefore, err := u.host.ReadFile(ctx, manifestPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if manifestBefore.Exists && (manifestBefore.Symlink || !manifestBefore.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, manifestPath)
	}

	changes := []contract.Change{fileChange(manifestPath, manifestBefore, manifestData)}
	cannotUndo := []string{}

	acctAction := contract.ActionNone
	if createdWorking {
		acctAction = contract.ActionCreate
		cannotUndo = append(cannotUndo, "removing created account "+cfg.WorkingUser+" requires a verified home archive and is refused if it is the sign-in account")
	}
	changes = append(changes, contract.Change{
		Target: "account:" + cfg.WorkingUser,
		Action: acctAction,
		Risk:   contract.RiskHigh,
	})

	if len(cfg.ExtraGroups) > 0 {
		grpAction := contract.ActionNone
		if createdWorking || !hasAllGroups(workingBefore.Groups, cfg.ExtraGroups) {
			grpAction = contract.ActionSet
		}
		changes = append(changes, contract.Change{
			Target: "account:groups:" + cfg.WorkingUser,
			Action: grpAction,
			Risk:   contract.RiskMedium,
		})
	}

	b := planBundle{
		osName:         osName,
		cfg:            cfg,
		manifestPath:   manifestPath,
		manifestData:   manifestData,
		manifestBefore: manifestBefore,
		workingBefore:  workingBefore,
		createdWorking: createdWorking,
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

// Apply re-checks pre-apply file and account drift, creates the working
// account if absent (with disabled password on macOS, AC-1), ensures extra
// groups, and writes accounts-state.json via tx.WriteFile.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}

	if err := verifyPreApplyState(ctx, u.host, b.manifestPath, b.manifestBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	curAcct, err := u.host.LookupAccount(ctx, b.cfg.WorkingUser)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if curAcct.Exists != b.workingBefore.Exists {
		return fmt.Errorf("apply %s: %w: account %s existence changed since plan", u.ID(), ErrPlanDrifted, b.cfg.WorkingUser)
	}

	// Record intended account/group state in the transaction BEFORE mutating
	// host account/group state so a failure or interruption is always durable
	// and recoverable through the engine (EPC-014 AC-2, AC-4).
	if !b.manifestBefore.Exists || !bytes.Equal(b.manifestBefore.Data, b.manifestData) {
		owner, err := u.host.Owner(ctx)
		if err != nil {
			return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
		}
		perm := filePerm
		if b.manifestBefore.Exists && b.manifestBefore.Mode != 0 {
			perm = b.manifestBefore.Mode
		}
		if err := tx.WriteFile(ctx, b.manifestPath, b.manifestData, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.manifestPath, err)
		}
	}

	// AC-8: Surface keyring/keychain warning BEFORE the password hand-over.
	tx.Emit(contract.Event{
		Unit: u.ID(),
		Kind: contract.EventWarning,
		Text: PasswordChangeWarning(b.osName, b.cfg.WorkingUser),
	})
	tx.Emit(contract.Event{
		Unit: u.ID(),
		Kind: contract.EventHandover,
		Text: AdminHandover(b.osName, b.cfg.AdminUser, "passwd "+b.cfg.WorkingUser),
	})

	if b.createdWorking {
		disabledPassword := b.osName == OSMacOS
		if err := u.host.CreateAccount(ctx, b.cfg.WorkingUser, disabledPassword, b.cfg.ExtraGroups); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	} else if len(b.cfg.ExtraGroups) > 0 && !hasAllGroups(curAcct.Groups, b.cfg.ExtraGroups) {
		if err := u.host.EnsureGroups(ctx, b.cfg.WorkingUser, b.cfg.ExtraGroups); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}
	return nil
}

// Verify checks accounts-state.json, working account presence + groups, and on
// macOS confirms PasswordDisabled == true for newly created accounts (AC-1).
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var manifestIssues, acctIssues, macPwdIssues []string
	mState, err := u.host.ReadFile(ctx, b.manifestPath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !mState.Exists || mState.Symlink || !mState.Regular || !bytes.Equal(mState.Data, b.manifestData) {
		manifestIssues = append(manifestIssues, b.manifestPath+" missing or differs from plan")
	}

	acct, err := u.host.LookupAccount(ctx, b.cfg.WorkingUser)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !acct.Exists {
		acctIssues = append(acctIssues, "working account "+b.cfg.WorkingUser+" does not exist")
	} else if !hasAllGroups(acct.Groups, b.cfg.ExtraGroups) {
		acctIssues = append(acctIssues, "working account "+b.cfg.WorkingUser+" missing required groups")
	}
	if b.osName == OSMacOS && b.createdWorking && (!acct.Exists || !acct.PasswordDisabled) {
		macPwdIssues = append(macPwdIssues, "macOS account "+b.cfg.WorkingUser+" does not have a disabled password")
	}

	checks := []contract.CheckResult{
		{Name: CheckManifest, OK: len(manifestIssues) == 0, Detail: detailOrOK(manifestIssues)},
		{Name: CheckWorkingAccount, OK: len(acctIssues) == 0, Detail: detailOrOK(acctIssues)},
	}
	if b.osName == OSMacOS {
		checks = append(checks, contract.CheckResult{
			Name:   CheckMacOSAuthDisabled,
			OK:     len(macPwdIssues) == 0,
			Detail: detailOrOK(macPwdIssues),
		})
	}
	outcome := contract.OutcomeVerified
	if len(manifestIssues) > 0 || len(acctIssues) > 0 || len(macPwdIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// RemoveAccountSafely enforces EPC-014 AC-2, AC-5, and AC-6 using trusted
// manifest state and live account lookup (never an untrusted caller sign-in):
//   - Forbids account removal in single topology or for admin/sign-in accounts.
//   - Refuses to remove any account until its home archive exists, binds to
//     the eligible account and its current home, and passes SHA-256 verification.
func (u *Unit) RemoveAccountSafely(ctx context.Context, manifest StateManifest, archive ArchiveRecord) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("remove account %s: %w", manifest.WorkingUser, err)
	}
	if manifest.Topology == TopologySingle ||
		!manifest.CreatedWorking ||
		manifest.WorkingUser == "" ||
		manifest.WorkingUser == manifest.SignInAccount ||
		manifest.WorkingUser == manifest.AdminUser {
		return fmt.Errorf("%w: %q cannot be removed (topology=%s, created=%t)", ErrSignInAccountProtected, manifest.WorkingUser, manifest.Topology, manifest.CreatedWorking)
	}
	curAcct, err := u.host.LookupAccount(ctx, manifest.WorkingUser)
	if err != nil {
		return fmt.Errorf("remove account %s: %w", manifest.WorkingUser, err)
	}
	if !curAcct.Exists {
		return nil
	}
	if err := VerifyArchive(archive, u.host.ArchiveDir(), manifest.WorkingUser, curAcct.HomeDir); err != nil {
		return fmt.Errorf("remove account %s: %w", manifest.WorkingUser, err)
	}
	if err := u.host.DeleteAccount(ctx, manifest.WorkingUser); err != nil {
		return fmt.Errorf("remove account %s: %w", manifest.WorkingUser, err)
	}
	return nil
}

// Revert pre-validates post-apply drift and backup Before digests BEFORE
// mutating anything, restores added groups or removes a newly created
// non-sign-in working account (ONLY after verifying its home archive in
// ArchiveDir), and then restores or removes accounts-state.json byte-for-byte.
// It is retry-safe and idempotent if interrupted mid-revert (AC-2, AC-4, AC-5).
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}
	reader, _ := tx.(BackupReader)
	preloaded := make(map[contract.BackupRef][]byte, len(r.Changes))
	alreadyDone := make([]bool, len(r.Changes))
	var appliedManifest *StateManifest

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
			if ch.Target == u.manifestPath() {
				var m StateManifest
				if err := json.Unmarshal(cur.Data, &m); err == nil {
					appliedManifest = &m
				}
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

			cur, err := u.host.ReadFile(ctx, ch.Target)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.Exists || cur.Symlink || !cur.Regular {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if bytes.Equal(cur.Data, orig) {
				alreadyDone[i] = true
				continue
			}
			if ch.After != "" && digestBytes(cur.Data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if ch.Target == u.manifestPath() {
				var m StateManifest
				if err := json.Unmarshal(cur.Data, &m); err == nil {
					appliedManifest = &m
				}
			}
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}

	// Restore account/group state recorded in the applied manifest BEFORE
	// removing or restoring accounts-state.json so an interrupted revert can
	// always retry cleanly.
	if appliedManifest != nil {
		if !appliedManifest.CreatedWorking && len(appliedManifest.AddedGroups) > 0 {
			if err := u.host.RemoveGroups(ctx, appliedManifest.WorkingUser, appliedManifest.AddedGroups); err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
		} else if appliedManifest.CreatedWorking &&
			appliedManifest.Topology == TopologySeparate &&
			appliedManifest.WorkingUser != appliedManifest.SignInAccount &&
			appliedManifest.WorkingUser != appliedManifest.AdminUser {
			curAcct, err := u.host.LookupAccount(ctx, appliedManifest.WorkingUser)
			if err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
			if curAcct.Exists {
				rec, err := LoadArchiveRecord(u.host.ArchiveDir(), appliedManifest.WorkingUser)
				if err != nil {
					return fmt.Errorf("revert %s: %w", u.ID(), err)
				}
				if err := u.RemoveAccountSafely(ctx, *appliedManifest, rec); err != nil {
					return fmt.Errorf("revert %s: %w", u.ID(), err)
				}
			}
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
			if cur, err := u.host.ReadFile(ctx, ch.Target); err == nil && cur.Exists && cur.Regular && cur.Mode != 0 {
				perm = cur.Mode
			}
			if err := tx.WriteFile(ctx, ch.Target, preloaded[ch.Backup], perm, owner); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}
	return nil
}

func (u *Unit) manifestPath() string { return filepath.Join(u.host.StateDir(), ManifestFilename) }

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

func hasAllGroups(have, want []string) bool {
	for _, g := range want {
		if !slices.Contains(have, g) {
			return false
		}
	}
	return true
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

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	h := sha256.New()
	_, _ = h.Write([]byte(b.osName + "\x00" + b.manifestPath + "\x00"))
	_, _ = h.Write(b.manifestData)
	_, _ = h.Write([]byte{0})
	if b.manifestBefore.Exists {
		_, _ = h.Write([]byte("m=1:"))
	} else {
		_, _ = h.Write([]byte("m=0:"))
	}
	_, _ = h.Write(b.manifestBefore.Data)
	_, _ = h.Write([]byte{0})
	if b.workingBefore.Exists {
		_, _ = h.Write([]byte("w=1:"))
	} else {
		_, _ = h.Write([]byte("w=0:"))
	}
	if b.workingBefore.PasswordDisabled {
		_, _ = h.Write([]byte("pwd=disabled:"))
	} else {
		_, _ = h.Write([]byte("pwd=enabled:"))
	}
	_, _ = h.Write([]byte(strings.Join(b.workingBefore.Groups, ",")))
	sum := hex.EncodeToString(h.Sum(nil))
	return contract.PlanID("accounts-" + sum[:16]), contract.Digest(sum)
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
