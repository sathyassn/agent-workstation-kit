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
	"time"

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
	ActiveSignInUsers(ctx context.Context) ([]string, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	LookupAccount(ctx context.Context, name string) (AccountState, error)
	CreateAccount(ctx context.Context, name string, disabledPassword bool, groups []string) error
	EnsureGroups(ctx context.Context, name string, groups []string) error
	RemoveGroups(ctx context.Context, name string, groups []string) error
	DeleteAccount(ctx context.Context, name string) error
}

// NativeTxHost is an optional Host capability indicating whether account/group
// mutations should run natively through contract.Tx.Run instead of a custom
// injected AccountManager or CommandRunner.
type NativeTxHost interface {
	UseTxRun() bool
	MacOSUID() int
}

// UIDChecker is an optional Host capability for probing whether a numeric UID
// is already allocated on the host (used on macOS to avoid UniqueID collisions).
type UIDChecker interface {
	UIDExists(ctx context.Context, uid int) (bool, error)
}

// UIDLookupFunc reports whether uid is already allocated on the host.
type UIDLookupFunc func(ctx context.Context, uid int) (bool, error)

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

// OSHost is the default Host backed by the local filesystem and native OS
// account commands (or an injected AccountManager / CommandRunner in tests).
type OSHost struct {
	osName        string
	stateDir      string
	archiveDir    string
	mgr           AccountManager
	cmdRunner     CommandRunner
	activeSignIns []string
	hasSignIns    bool
	macOSUID      int
	uidLookup     UIDLookupFunc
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
// account/group command execution path.
func WithCommandRunner(fn CommandRunner) OSHostOption { return func(h *OSHost) { h.cmdRunner = fn } }

// WithActiveSignInUsers overrides live sign-in / SUDO_USER / active session
// detection for tests.
func WithActiveSignInUsers(users []string) OSHostOption {
	return func(h *OSHost) {
		h.activeSignIns = slices.Clone(users)
		h.hasSignIns = true
	}
}

// WithMacOSUID overrides the starting UniqueID allocated for new macOS accounts (>= 501).
func WithMacOSUID(uid int) OSHostOption { return func(h *OSHost) { h.macOSUID = uid } }

// WithUIDLookup injects a UID allocation probe for tests.
func WithUIDLookup(fn UIDLookupFunc) OSHostOption { return func(h *OSHost) { h.uidLookup = fn } }

// NewOSHost constructs an OSHost for osName ("linux" or "macos").
func NewOSHost(osName string, opts ...OSHostOption) *OSHost {
	h := &OSHost{
		osName:     osName,
		stateDir:   DefaultStateDir,
		archiveDir: DefaultArchiveDir,
		macOSUID:   defaultMacOSUID,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

// UseTxRun reports whether Unit should execute native OS account commands
// through contract.Tx.Run (true when no custom AccountManager or CommandRunner
// is injected).
func (h *OSHost) UseTxRun() bool { return h.mgr == nil && h.cmdRunner == nil }

// MacOSUID returns the starting UniqueID used when creating a new macOS account.
func (h *OSHost) MacOSUID() int {
	if h.macOSUID >= 501 {
		return h.macOSUID
	}
	return defaultMacOSUID
}

// UIDExists reports whether numeric uid is already allocated on the host.
func (h *OSHost) UIDExists(ctx context.Context, uid int) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("lookup uid %d: %w", uid, err)
	}
	if h.uidLookup != nil {
		return h.uidLookup(ctx, uid)
	}
	if _, err := user.LookupId(strconv.Itoa(uid)); err != nil {
		var unknown user.UnknownUserIdError
		if errors.As(err, &unknown) {
			return false, nil
		}
		return false, fmt.Errorf("lookup uid %d: %w", uid, err)
	}
	return true, nil
}

// ActiveSignInUsers returns the deduplicated list of live sign-in, SUDO_USER,
// and current-session accounts on the host so Revert never removes an active
// sign-in account even if accounts.signin was configured differently.
func (h *OSHost) ActiveSignInUsers(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("active sign-in users: %w", err)
	}
	if h.hasSignIns {
		return slices.Clone(h.activeSignIns), nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, envKey := range []string{"SUDO_USER", "LOGNAME", "USER"} {
		add(os.Getenv(envKey))
	}
	if u, err := user.Current(); err == nil {
		add(u.Username)
	}
	return out, nil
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

func (h *OSHost) runCommands(ctx context.Context, cmds [][]string) error {
	runner := h.cmdRunner
	if runner == nil {
		runner = func(runCtx context.Context, argv []string) error {
			cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...) //nolint:gosec // trusted static system binary from Build*Commands
			if out, runErr := cmd.CombinedOutput(); runErr != nil {
				return fmt.Errorf("%s failed: %w (%s)", argv[0], runErr, strings.TrimSpace(string(out)))
			}
			return nil
		}
	}
	for _, argv := range cmds {
		if err := runner(ctx, argv); err != nil {
			return fmt.Errorf("%s: %w", argv[0], err)
		}
	}
	return nil
}

// LookupAccount queries local account state via the configured AccountManager,
// or natively via os/user (plus group ID resolution) when no custom manager is
// injected.
func (h *OSHost) LookupAccount(ctx context.Context, name string) (AccountState, error) {
	if err := ctx.Err(); err != nil {
		return AccountState{}, fmt.Errorf("lookup account %s: %w", name, err)
	}
	if h.mgr != nil {
		st, err := h.mgr.Lookup(ctx, name)
		if err != nil {
			return AccountState{}, fmt.Errorf("lookup account %s: %w", name, err)
		}
		return st, nil
	}
	u, err := user.Lookup(name)
	if err != nil {
		var unknown user.UnknownUserError
		if errors.As(err, &unknown) {
			return AccountState{Exists: false}, nil
		}
		return AccountState{}, fmt.Errorf("lookup account %s: %w", name, err)
	}
	gids, err := u.GroupIds()
	if err != nil {
		return AccountState{}, fmt.Errorf("lookup groups for %s: %w", name, err)
	}
	groups := make([]string, 0, len(gids))
	for _, gid := range gids {
		if grp, gErr := user.LookupGroupId(gid); gErr == nil && grp.Name != "" {
			groups = append(groups, grp.Name)
		}
	}
	slices.Sort(groups)
	pwdDisabled := false
	if h.osName == OSMacOS {
		if out, err := exec.CommandContext(ctx, dsclBin, ".", "-read", "/Users/"+name, "AuthenticationAuthority").CombinedOutput(); err == nil { //nolint:gosec // static dscl read
			pwdDisabled = strings.Contains(string(out), ";DisabledUser;")
		}
	}
	return AccountState{
		Exists:           true,
		HomeDir:          u.HomeDir,
		PasswordDisabled: pwdDisabled,
		Groups:           groups,
	}, nil
}

// CreateAccount creates a local account via the configured AccountManager, or
// via BuildCreateAccountCommandsWithUID + the host command runner when no
// custom AccountManager is injected (EPC-014 AC-1). On macOS, if any step
// fails after creating the directory record, a cleanup delete runs so no
// partial account is left behind.
func (h *OSHost) CreateAccount(ctx context.Context, name string, disabledPassword bool, groups []string) error {
	if h.mgr != nil {
		if err := h.mgr.Create(ctx, name, disabledPassword, groups); err != nil {
			return fmt.Errorf("create account %s: %w", name, err)
		}
		return nil
	}
	cmds, err := BuildCreateAccountCommandsWithUID(h.osName, name, disabledPassword, groups, h.MacOSUID())
	if err != nil {
		return fmt.Errorf("build create commands for %s: %w", name, err)
	}
	for i, argv := range cmds {
		if err := h.runCommands(ctx, [][]string{argv}); err != nil {
			if h.osName == OSMacOS && i > 0 {
				if cleanupCmds, cErr := BuildDeleteAccountCommands(OSMacOS, name); cErr == nil {
					_ = h.runCommands(ctx, cleanupCmds)
				}
			}
			return fmt.Errorf("create account %s (%s): %w", name, argv[0], err)
		}
	}
	return nil
}

// EnsureGroups ensures groups on name via the configured AccountManager or
// native OS commands.
func (h *OSHost) EnsureGroups(ctx context.Context, name string, groups []string) error {
	if h.mgr != nil {
		if err := h.mgr.EnsureGroups(ctx, name, groups); err != nil {
			return fmt.Errorf("ensure groups on %s: %w", name, err)
		}
		return nil
	}
	cmds, err := BuildEnsureGroupsCommands(h.osName, name, groups)
	if err != nil {
		return fmt.Errorf("build ensure-groups commands for %s: %w", name, err)
	}
	if err := h.runCommands(ctx, cmds); err != nil {
		return fmt.Errorf("ensure groups on %s: %w", name, err)
	}
	return nil
}

// RemoveGroups removes groups added during Apply via the configured
// AccountManager or native OS commands.
func (h *OSHost) RemoveGroups(ctx context.Context, name string, groups []string) error {
	if h.mgr != nil {
		if err := h.mgr.RemoveGroups(ctx, name, groups); err != nil {
			return fmt.Errorf("remove groups on %s: %w", name, err)
		}
		return nil
	}
	cmds, err := BuildRemoveGroupsCommands(h.osName, name, groups)
	if err != nil {
		return fmt.Errorf("build remove-groups commands for %s: %w", name, err)
	}
	if err := h.runCommands(ctx, cmds); err != nil {
		return fmt.Errorf("remove groups on %s: %w", name, err)
	}
	return nil
}

// DeleteAccount deletes a local account via the configured AccountManager or
// native OS commands.
func (h *OSHost) DeleteAccount(ctx context.Context, name string) error {
	if h.mgr != nil {
		if err := h.mgr.Delete(ctx, name); err != nil {
			return fmt.Errorf("delete account %s: %w", name, err)
		}
		return nil
	}
	cmds, err := BuildDeleteAccountCommands(h.osName, name)
	if err != nil {
		return fmt.Errorf("build delete commands for %s: %w", name, err)
	}
	if err := h.runCommands(ctx, cmds); err != nil {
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
	chosenMacUID   int
	changes        []contract.Change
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
		OwnedStateKeys: []contract.StateKey{"accounts.working", "accounts.groups"},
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
	chosenMacUID := 0
	if osName == OSMacOS && createdWorking {
		_, startUID := u.useTxRun()
		if nh, ok := u.host.(NativeTxHost); ok {
			startUID = nh.MacOSUID()
		}
		if checker, ok := u.host.(UIDChecker); ok {
			const maxUIDProbe = 100
			for cand := startUID; cand < startUID+maxUIDProbe; cand++ {
				taken, uErr := checker.UIDExists(ctx, cand)
				if uErr != nil {
					return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), uErr)
				}
				if !taken {
					chosenMacUID = cand
					break
				}
			}
			if chosenMacUID == 0 {
				blockers = append(blockers, fmt.Sprintf("no free macOS UniqueID found in range %d..%d", startUID, startUID+maxUIDProbe-1))
			}
		} else {
			chosenMacUID = startUID
		}
	}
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
		chosenMacUID:   chosenMacUID,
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
		CannotUndo:  cannotUndo,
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
	if err := verifyPreApplyState(ctx, u.host, b.manifestPath, b.manifestBefore); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	curAcct, err := u.host.LookupAccount(ctx, b.cfg.WorkingUser)
	if err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if curAcct.Exists != b.workingBefore.Exists {
		return fmt.Errorf("preconditions %s: %w: account %s existence changed since plan", u.ID(), ErrPlanDrifted, b.cfg.WorkingUser)
	}
	if !b.createdWorking && !sameGroupSet(curAcct.Groups, b.workingBefore.Groups) {
		return fmt.Errorf("preconditions %s: %w: account %s groups changed since plan", u.ID(), ErrPlanDrifted, b.cfg.WorkingUser)
	}
	return nil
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
	if !b.createdWorking && !sameGroupSet(curAcct.Groups, b.workingBefore.Groups) {
		return fmt.Errorf("apply %s: %w: account %s groups changed since plan", u.ID(), ErrPlanDrifted, b.cfg.WorkingUser)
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

	// AC-1 & AC-8: Only emit password guidance when creating a new working
	// account. On macOS, AC-1 disables the password so emit a note rather than
	// a passwd handover. On Linux, emit the keyring warning BEFORE the command.
	if b.createdWorking {
		if b.osName == OSMacOS {
			tx.Emit(contract.Event{
				Unit: u.ID(),
				Kind: contract.EventOutput,
				Text: fmt.Sprintf("Account %s will be created on macOS with a disabled password (it cannot sign in with a password). If you ever set a password later: %s", b.cfg.WorkingUser, PasswordChangeWarning(b.osName, b.cfg.WorkingUser)),
			})
		} else {
			tx.Emit(contract.Event{
				Unit: u.ID(),
				Kind: contract.EventWarning,
				Text: PasswordChangeWarning(b.osName, b.cfg.WorkingUser),
			})
			tx.Emit(contract.Event{
				Unit: u.ID(),
				Kind: contract.EventHandover,
				Text: PasswordSetHandover(b.osName, b.cfg.AdminUser, b.cfg.WorkingUser),
			})
		}
	}

	if b.createdWorking {
		disabledPassword := b.osName == OSMacOS
		if err := u.createAccount(ctx, tx, b.osName, b.cfg.WorkingUser, disabledPassword, b.cfg.ExtraGroups, b.chosenMacUID); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	} else if len(b.cfg.ExtraGroups) > 0 && !hasAllGroups(curAcct.Groups, b.cfg.ExtraGroups) {
		if err := u.ensureGroups(ctx, tx, b.osName, b.cfg.WorkingUser, b.cfg.ExtraGroups); err != nil {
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

// ArchiveWorkingHome archives the eligible working account's live home
// directory into u.host.ArchiveDir() bound to manifestDigest so Revert can
// verify freshness and manifest binding before deleting the account.
func (u *Unit) ArchiveWorkingHome(ctx context.Context, manifest StateManifest, manifestDigest contract.Digest) (ArchiveRecord, error) {
	if err := ctx.Err(); err != nil {
		return ArchiveRecord{}, fmt.Errorf("archive working home %s: %w", manifest.WorkingUser, err)
	}
	curAcct, err := u.host.LookupAccount(ctx, manifest.WorkingUser)
	if err != nil {
		return ArchiveRecord{}, fmt.Errorf("archive working home %s: %w", manifest.WorkingUser, err)
	}
	if !curAcct.Exists || curAcct.HomeDir == "" {
		return ArchiveRecord{}, fmt.Errorf("%w: account %s has no live home directory to archive", ErrArchiveRequired, manifest.WorkingUser)
	}
	archivePath := filepath.Join(u.host.ArchiveDir(), manifest.WorkingUser+".tar.gz")
	return ArchiveHomeForManifest(ctx, manifest.WorkingUser, curAcct.HomeDir, archivePath, manifestDigest)
}

// RemoveAccountSafely enforces EPC-014 AC-2, AC-5, and AC-6 using trusted
// manifest state, live active sign-in / SUDO_USER checks, and live account
// lookup (never an untrusted caller sign-in):
//   - Forbids account removal in single topology, for admin/sign-in accounts,
//     or for any live sign-in / SUDO_USER / active-session account.
//   - Refuses to remove any account until its home archive exists, binds to
//     the eligible account and its non-empty current home, and passes SHA-256.
func (u *Unit) RemoveAccountSafely(ctx context.Context, manifest StateManifest, archive ArchiveRecord) error {
	return u.removeAccountSafelyWithTx(ctx, nil, manifest, archive, "")
}

func (u *Unit) removeAccountSafelyWithTx(ctx context.Context, tx contract.Tx, manifest StateManifest, archive ArchiveRecord, expectedManifestDigest contract.Digest) error {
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
	activeUsers, err := u.host.ActiveSignInUsers(ctx)
	if err != nil {
		return fmt.Errorf("remove account %s: %w", manifest.WorkingUser, err)
	}
	if slices.Contains(activeUsers, manifest.WorkingUser) {
		return fmt.Errorf("%w: %q is an active sign-in or SUDO_USER session account", ErrSignInAccountProtected, manifest.WorkingUser)
	}
	curAcct, err := u.host.LookupAccount(ctx, manifest.WorkingUser)
	if err != nil {
		return fmt.Errorf("remove account %s: %w", manifest.WorkingUser, err)
	}
	if !curAcct.Exists {
		return nil
	}
	if err := VerifyArchiveForManifest(archive, u.host.ArchiveDir(), manifest.WorkingUser, curAcct.HomeDir, expectedManifestDigest); err != nil {
		return fmt.Errorf("remove account %s: %w", manifest.WorkingUser, err)
	}
	liveHash, err := HashHomeArchive(ctx, curAcct.HomeDir)
	if err != nil {
		return fmt.Errorf("remove account %s: %w: hash live home: %w", manifest.WorkingUser, ErrArchiveRequired, err)
	}
	if liveHash != archive.SHA256 {
		return fmt.Errorf("remove account %s: %w: live home %s changed since archive was created", manifest.WorkingUser, ErrArchiveRequired, curAcct.HomeDir)
	}
	if err := u.deleteAccount(ctx, tx, manifest.OS, manifest.WorkingUser); err != nil {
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
	var appliedManifestDigest contract.Digest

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
			if cur.Symlink || !cur.Regular || ch.After == "" || digestBytes(cur.Data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if ch.Target == u.manifestPath() {
				var m StateManifest
				if err := json.Unmarshal(cur.Data, &m); err == nil {
					appliedManifest = &m
					appliedManifestDigest = ch.After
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
			if ch.After == "" || digestBytes(cur.Data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if ch.Target == u.manifestPath() {
				var m StateManifest
				if err := json.Unmarshal(cur.Data, &m); err == nil {
					appliedManifest = &m
					appliedManifestDigest = ch.After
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
			curAcct, err := u.host.LookupAccount(ctx, appliedManifest.WorkingUser)
			if err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
			if curAcct.Exists {
				var stillPresent []string
				for _, g := range appliedManifest.AddedGroups {
					if slices.Contains(curAcct.Groups, g) {
						stillPresent = append(stillPresent, g)
					}
				}
				if len(stillPresent) > 0 {
					if err := u.removeGroups(ctx, tx, appliedManifest.OS, appliedManifest.WorkingUser, stillPresent); err != nil {
						return fmt.Errorf("revert %s: %w", u.ID(), err)
					}
				}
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
				if err := u.removeAccountSafelyWithTx(ctx, tx, *appliedManifest, rec, appliedManifestDigest); err != nil {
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

func (u *Unit) useTxRun() (bool, int) {
	if nh, ok := u.host.(NativeTxHost); ok && nh.UseTxRun() {
		return true, nh.MacOSUID()
	}
	return false, defaultMacOSUID
}

func runTxCommands(ctx context.Context, tx contract.Tx, cmds [][]string) error {
	for _, argv := range cmds {
		res, err := tx.Run(ctx, contract.Command{Argv: argv, Timeout: 30 * time.Second})
		if err != nil {
			return fmt.Errorf("%s: %w", argv[0], err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("%s exited with code %d", argv[0], res.ExitCode)
		}
	}
	return nil
}

func (u *Unit) createAccount(ctx context.Context, tx contract.Tx, osName, name string, disabledPassword bool, groups []string, chosenMacUID int) error {
	if useTx, macUID := u.useTxRun(); useTx && tx != nil {
		if chosenMacUID >= 501 {
			macUID = chosenMacUID
		}
		cmds, err := BuildCreateAccountCommandsWithUID(osName, name, disabledPassword, groups, macUID)
		if err != nil {
			return err
		}
		for i, argv := range cmds {
			if err := runTxCommands(ctx, tx, [][]string{argv}); err != nil {
				if osName == OSMacOS && i > 0 {
					if cleanupCmds, cErr := BuildDeleteAccountCommands(OSMacOS, name); cErr == nil {
						_ = runTxCommands(ctx, tx, cleanupCmds)
					}
				}
				return fmt.Errorf("create account %s: %w", name, err)
			}
		}
		return nil
	}
	if err := u.host.CreateAccount(ctx, name, disabledPassword, groups); err != nil {
		return fmt.Errorf("create account %s: %w", name, err)
	}
	return nil
}

func (u *Unit) ensureGroups(ctx context.Context, tx contract.Tx, osName, name string, groups []string) error {
	if useTx, _ := u.useTxRun(); useTx && tx != nil {
		cmds, err := BuildEnsureGroupsCommands(osName, name, groups)
		if err != nil {
			return err
		}
		return runTxCommands(ctx, tx, cmds)
	}
	if err := u.host.EnsureGroups(ctx, name, groups); err != nil {
		return fmt.Errorf("ensure groups on %s: %w", name, err)
	}
	return nil
}

func (u *Unit) removeGroups(ctx context.Context, tx contract.Tx, osName, name string, groups []string) error {
	if useTx, _ := u.useTxRun(); useTx && tx != nil {
		cmds, err := BuildRemoveGroupsCommands(osName, name, groups)
		if err != nil {
			return err
		}
		return runTxCommands(ctx, tx, cmds)
	}
	if err := u.host.RemoveGroups(ctx, name, groups); err != nil {
		return fmt.Errorf("remove groups on %s: %w", name, err)
	}
	return nil
}

func (u *Unit) deleteAccount(ctx context.Context, tx contract.Tx, osName, name string) error {
	if useTx, _ := u.useTxRun(); useTx && tx != nil {
		if osName == "" {
			osName = u.host.OS()
		}
		cmds, err := BuildDeleteAccountCommands(osName, name)
		if err != nil {
			return err
		}
		return runTxCommands(ctx, tx, cmds)
	}
	if err := u.host.DeleteAccount(ctx, name); err != nil {
		return fmt.Errorf("delete account %s: %w", name, err)
	}
	return nil
}

func sameGroupSet(a, b []string) bool {
	sa := slices.Clone(a)
	sb := slices.Clone(b)
	slices.Sort(sa)
	slices.Sort(sb)
	return slices.Equal(slices.Compact(sa), slices.Compact(sb))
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
	if b.chosenMacUID != 0 {
		_, _ = h.Write([]byte("\x00uid=" + strconv.Itoa(b.chosenMacUID)))
	}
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
