package machineidentity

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
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Check names reported by Verify.
const (
	CheckHostnameState = "machine-identity.hostname_state"
	CheckHostsBlock    = "machine-identity.hosts_block"
)

const (
	filePerm            fs.FileMode = 0o644
	fullModeMask        fs.FileMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	maxCachedPlans      int         = 32
	hostnameSnapshotVer int         = 1
)

const hostnameTargetPrefix = string(contract.ProviderHostname) + ":"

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

// HostnameKeyClearer clears a single hostname key (for example a previously
// unset macOS HostName) without touching other hostname keys.
type HostnameKeyClearer func(ctx context.Context, key contract.StateKey) error

// Host abstracts filesystem, receipt lookup, and hostname StateProvider access.
type Host interface {
	OS() string
	HostsPath() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	HostnameProvider() contract.StateProvider
	ClearHostnameKey(ctx context.Context, key contract.StateKey) error
	LatestReceipt(ctx context.Context) (*contract.Receipt, bool, error)
}

// BackupReader is the optional backup-lookup capability supplied by a revert Tx.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// BackupMetaReader is the optional metadata-lookup capability supplied by a
// manifest-backed revert Tx so file restores preserve original mode and owner.
type BackupMetaReader interface {
	BackupMeta(ref contract.BackupRef) (FileMetadata, bool)
}

// OSHost is the default Host backed by the local filesystem and a hostname
// contract.StateProvider (linux.HostnameProvider or darwin.HostnameProvider).
type OSHost struct {
	osName      string
	hostsPath   string
	receiptsDir string
	provider    contract.StateProvider
	runner      platform.CommandRunner
	keyClearer  HostnameKeyClearer
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithHostsPath overrides /etc/hosts (Linux).
func WithHostsPath(path string) OSHostOption { return func(h *OSHost) { h.hostsPath = path } }

// WithHostnameProvider injects the hostname contract.StateProvider.
func WithHostnameProvider(p contract.StateProvider) OSHostOption {
	return func(h *OSHost) { h.provider = p }
}

// WithCommandRunner injects the CommandRunner used to clear an individual
// previously-unset hostname key without restoring untouched keys.
func WithCommandRunner(r platform.CommandRunner) OSHostOption {
	return func(h *OSHost) { h.runner = r }
}

// WithHostnameKeyClearer injects a custom single-key hostname clearer.
func WithHostnameKeyClearer(fn HostnameKeyClearer) OSHostOption {
	return func(h *OSHost) { h.keyClearer = fn }
}

// WithReceiptsDir configures the engine receipts directory inspected by Status
// on platforms without a managed file marker (macOS).
func WithReceiptsDir(dir string) OSHostOption {
	return func(h *OSHost) { h.receiptsDir = dir }
}

// NewOSHost constructs an OSHost for osName ("linux" or "macos").
func NewOSHost(osName string, opts ...OSHostOption) *OSHost {
	h := &OSHost{
		osName:    osName,
		hostsPath: DefaultHostsPath,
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

// HostsPath returns the path to /etc/hosts.
func (h *OSHost) HostsPath() string { return h.hostsPath }

// HostnameProvider returns the configured hostname StateProvider.
func (h *OSHost) HostnameProvider() contract.StateProvider { return h.provider }

// ClearHostnameKey clears a single previously-unset hostname key via the
// OS-native CLI (hostnamectl or scutil) without touching any other key.
func (h *OSHost) ClearHostnameKey(ctx context.Context, key contract.StateKey) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("clear %s: %w", key, err)
	}
	if h.keyClearer != nil {
		return h.keyClearer(ctx, key)
	}
	runner := platform.CommandRunnerFromContext(ctx)
	if runner == nil {
		runner = h.runner
	}
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	var argv []string
	if h.osName == OSLinux {
		var flag string
		switch key {
		case platform.HostnameKeyStatic:
			flag = "--static"
		case platform.HostnameKeyPretty:
			flag = "--pretty"
		case platform.HostnameKeyTransient:
			flag = "--transient"
		default:
			return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
		}
		argv = []string{"/usr/bin/hostnamectl", "set-hostname", flag, ""}
	} else {
		var scKey string
		switch key {
		case platform.HostnameKeyStatic:
			scKey = "HostName"
		case platform.HostnameKeyPretty:
			scKey = "ComputerName"
		case platform.HostnameKeyLocal:
			scKey = "LocalHostName"
		default:
			return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
		}
		argv = []string{"/usr/sbin/scutil", "--set", scKey, ""}
	}
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv: argv,
		Env:  []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"},
	})
	if err != nil {
		return fmt.Errorf("clear %s: %w", key, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: clear %s exited %d: %s",
			platform.ErrProviderCommandFailed, key, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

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
	data, err := os.ReadFile(path) //nolint:gosec // owned /etc/hosts path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

// LatestReceipt returns the most recent receipt for contract.UnitMachineIdentity
// from the configured receipts directory.
func (h *OSHost) LatestReceipt(ctx context.Context) (*contract.Receipt, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, fmt.Errorf("latest receipt: %w", err)
	}
	if h.receiptsDir == "" {
		return nil, false, nil
	}
	entries, err := os.ReadDir(h.receiptsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read receipts dir %s: %w", h.receiptsDir, err)
	}
	var latest *contract.Receipt
	for _, en := range entries {
		if en.IsDir() || !strings.HasSuffix(en.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(h.receiptsDir, en.Name())) //nolint:gosec // configured receipts directory
		if err != nil {
			continue
		}
		var rec contract.Receipt
		if err := json.Unmarshal(raw, &rec); err != nil {
			continue
		}
		if rec.Unit != contract.UnitMachineIdentity {
			continue
		}
		if rec.Outcome != contract.OutcomeVerified {
			continue
		}
		if !receiptHasHostnameChanges(rec) {
			continue
		}
		if latest == nil || rec.Time.After(latest.Time) ||
			(rec.Time.Equal(latest.Time) && rec.RunID > latest.RunID) {
			cp := rec
			latest = &cp
		}
	}
	if latest == nil {
		return nil, false, nil
	}
	return latest, true, nil
}

type stateSpec struct {
	key    contract.StateKey
	before string
	want   string
}

type planBundle struct {
	osName      string
	cfg         Config
	states      []stateSpec
	hostsPath   string
	hostsBlock  contract.ManagedBlock
	hostsAfter  []byte
	hostsBefore FileState
	changes     []contract.Change
	planDigest  contract.Digest
}

// Unit implements contract.Unit for contract.UnitMachineIdentity (EPC-014).
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a machine-identity Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitMachineIdentity.
func (u *Unit) ID() contract.UnitID { return contract.UnitMachineIdentity }

// Describe returns static metadata, owned paths, and owned state keys.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	ownedPaths := []string{}
	ownedKeys := []contract.StateKey{
		platform.HostnameKeyStatic,
		platform.HostnameKeyPretty,
	}
	if u.host.OS() == OSLinux {
		ownedPaths = append(ownedPaths, u.host.HostsPath())
	} else {
		ownedKeys = append(ownedKeys, platform.HostnameKeyLocal)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitPackages},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     ownedPaths,
		OwnedStateKeys: ownedKeys,
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports whether the machine-identity unit has been applied.
// On Linux, Applied reflects the managed block in /etc/hosts.
// On macOS, Applied is true only when a verified receipt exists and every
// recorded hostname key matches live provider state.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if u.host.OS() == OSLinux {
		st, err := u.host.ReadFile(ctx, u.host.HostsPath())
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		if !st.Exists || st.Symlink || !st.Regular {
			return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}}, nil
		}
		_, found, err := ExtractManagedBlock(string(st.Data))
		if err != nil {
			return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{err.Error()}}, nil
		}
		return contract.Status{Unit: u.ID(), Applied: found, Drift: []string{}}, nil
	}

	prov := u.host.HostnameProvider()
	if prov == nil {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}}, nil
	}
	rec, found, err := u.host.LatestReceipt(ctx)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if !found || rec == nil {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}}, nil
	}
	var drift []string
	checked := 0
	for _, ch := range rec.Changes {
		if !strings.HasPrefix(ch.Target, hostnameTargetPrefix) || ch.After == "" {
			continue
		}
		key := contract.StateKey(strings.TrimPrefix(ch.Target, hostnameTargetPrefix))
		cur, err := prov.Read(ctx, key)
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: read %s: %w", u.ID(), key, err)
		}
		checked++
		if digestBytes([]byte(cur.Value)) != ch.After {
			drift = append(drift, fmt.Sprintf("%s drifted from receipt %s", key, rec.RunID))
		}
	}
	if checked == 0 {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}, LastReceipt: rec}, nil
	}
	if drift == nil {
		drift = []string{}
	}
	return contract.Status{Unit: u.ID(), Applied: len(drift) == 0, Drift: drift, LastReceipt: rec}, nil
}

// Plan validates hostname inputs, checks /etc/hosts for non-loopback conflicts
// on Linux, reads current hostname state, and builds the deterministic plan.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	osName := u.host.OS()
	cfg, nonDefaults, err := ParseConfig(osName, in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}
	prov := u.host.HostnameProvider()
	if prov == nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: no hostname provider configured", u.ID(), ErrInvalidConfig)
	}

	desired := []stateSpec{
		{key: platform.HostnameKeyStatic, want: cfg.Hostname},
		{key: platform.HostnameKeyPretty, want: cfg.PrettyName},
	}
	if osName == OSMacOS {
		desired = append(desired, stateSpec{key: platform.HostnameKeyLocal, want: cfg.LocalName})
	}

	changes := make([]contract.Change, 0, len(desired)+1)
	for i := range desired {
		cur, err := prov.Read(ctx, desired[i].key)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: read %s: %w", u.ID(), desired[i].key, err)
		}
		desired[i].before = cur.Value
		action := contract.ActionNone
		if cur.Value != desired[i].want {
			action = contract.ActionSet
		}
		changes = append(changes, contract.Change{
			Target: hostnameTargetPrefix + string(desired[i].key),
			Action: action,
			Before: digestBytes([]byte(cur.Value)),
			After:  digestBytes([]byte(desired[i].want)),
			Risk:   contract.RiskMedium,
		})
	}

	blockers := []string{}
	var hostsPath string
	var hostsBlock contract.ManagedBlock
	var hostsAfter []byte
	var hostsBefore FileState
	if osName == OSLinux {
		hostsPath = u.host.HostsPath()
		hostsDir := filepath.Dir(hostsPath)
		dirState, err := u.host.ReadFile(ctx, hostsDir)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if !dirState.Exists {
			blockers = append(blockers, hostsDir+" directory does not exist")
		} else if dirState.Symlink || dirState.Regular {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a directory", u.ID(), ErrInvalidConfig, hostsDir)
		}

		hostsBefore, err = u.host.ReadFile(ctx, hostsPath)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if hostsBefore.Exists && (hostsBefore.Symlink || !hostsBefore.Regular) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, hostsPath)
		}
		if hostsBefore.Exists {
			if err := CheckHostsConflicts(string(hostsBefore.Data), cfg.Hostname); err != nil {
				return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
			}
		}
		hostsBlock = ManagedHostsBlock(cfg.Hostname)
		afterStr, err := ApplyManagedBlock(string(hostsBefore.Data), hostsBlock)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		hostsAfter = []byte(afterStr)
		changes = append(changes, fileChange(hostsPath, hostsBefore, hostsAfter))
	}

	b := planBundle{
		osName:      osName,
		cfg:         cfg,
		states:      desired,
		hostsPath:   hostsPath,
		hostsBlock:  hostsBlock,
		hostsAfter:  hostsAfter,
		hostsBefore: hostsBefore,
		changes:     slices.Clone(changes),
	}
	planID, planDigest := computePlanID(b)
	b.planDigest = planDigest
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
	if p.StagedInputs == nil && p.Digest != b.planDigest {
		return fmt.Errorf("preconditions %s: %w: plan does not match approved digest", u.ID(), ErrPlanDrifted)
	}
	prov := u.host.HostnameProvider()
	if prov == nil {
		return fmt.Errorf("preconditions %s: %w: no hostname provider configured", u.ID(), ErrInvalidConfig)
	}
	for _, s := range b.states {
		cur, err := prov.Read(ctx, s.key)
		if err != nil {
			return fmt.Errorf("preconditions %s: read %s: %w", u.ID(), s.key, err)
		}
		if cur.Value != s.before {
			return fmt.Errorf("preconditions %s: %w: %s changed since plan", u.ID(), ErrPlanDrifted, s.key)
		}
	}
	if b.osName == OSLinux {
		if err := verifyPreApplyState(ctx, u.host, b.hostsPath, b.hostsBefore); err != nil {
			return fmt.Errorf("preconditions %s: %w", u.ID(), err)
		}
	}
	return nil
}

// Apply verifies the approved plan digest and change set, re-checks pre-apply
// state and file drift, sets hostname state keys via tx.SetState, and updates
// Linux /etc/hosts via tx.WriteFile / tx.EnsureBlock.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	// StageRootPlan replaces Plan.Digest with the engine's canonical digest
	// and populates Plan.StagedInputs after verifying the approval phrase;
	// direct unstaged Apply calls still bind strictly to b.planDigest.
	if p.Unit != u.ID() || !slices.Equal(p.Changes, b.changes) {
		return fmt.Errorf("apply %s: %w: plan does not match approved change set", u.ID(), ErrPlanDrifted)
	}
	if p.StagedInputs == nil && p.Digest != b.planDigest {
		return fmt.Errorf("apply %s: %w: plan does not match approved digest", u.ID(), ErrPlanDrifted)
	}
	prov := u.host.HostnameProvider()
	if prov == nil {
		return fmt.Errorf("apply %s: %w: no hostname provider configured", u.ID(), ErrInvalidConfig)
	}

	// Re-check hostname state drift before mutating anything.
	for _, s := range b.states {
		cur, err := prov.Read(ctx, s.key)
		if err != nil {
			return fmt.Errorf("apply %s: read %s: %w", u.ID(), s.key, err)
		}
		if cur.Value != s.before {
			return fmt.Errorf("apply %s: %w: %s changed since plan", u.ID(), ErrPlanDrifted, s.key)
		}
	}
	if b.osName == OSLinux {
		if err := verifyPreApplyState(ctx, u.host, b.hostsPath, b.hostsBefore); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}

	for _, s := range b.states {
		if s.before != s.want {
			if err := tx.SetState(ctx, prov, s.key, contract.State{Value: s.want}); err != nil {
				return fmt.Errorf("apply %s: set %s: %w", u.ID(), s.key, err)
			}
		}
	}

	if b.osName == OSLinux {
		if !b.hostsBefore.Exists {
			owner, err := u.host.Owner(ctx)
			if err != nil {
				return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
			}
			if err := tx.WriteFile(ctx, b.hostsPath, b.hostsAfter, filePerm, owner); err != nil {
				return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.hostsPath, err)
			}
		} else if !bytes.Equal(b.hostsBefore.Data, b.hostsAfter) {
			if err := tx.EnsureBlock(ctx, b.hostsPath, b.hostsBlock); err != nil {
				return fmt.Errorf("apply %s: ensure block %s: %w", u.ID(), b.hostsPath, err)
			}
		}
	}
	return nil
}

// Verify checks live hostname keys via HostnameProvider and (on Linux) the
// /etc/hosts managed block and absence of non-loopback conflicts.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	prov := u.host.HostnameProvider()
	if prov == nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w: no hostname provider configured", u.ID(), ErrInvalidConfig)
	}

	var stateIssues, hostsIssues []string
	for _, s := range b.states {
		cur, err := prov.Read(ctx, s.key)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: read %s: %w", u.ID(), s.key, err)
		}
		if cur.Value != s.want {
			stateIssues = append(stateIssues, fmt.Sprintf("%s=%q (want %q)", s.key, cur.Value, s.want))
		}
	}

	checks := []contract.CheckResult{
		{Name: CheckHostnameState, OK: len(stateIssues) == 0, Detail: detailOrOK(stateIssues)},
	}
	if b.osName == OSLinux {
		st, err := u.host.ReadFile(ctx, b.hostsPath)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		if !st.Exists || st.Symlink || !st.Regular {
			hostsIssues = append(hostsIssues, b.hostsPath+" missing or not a regular file")
		} else {
			body, found, err := ExtractManagedBlock(string(st.Data))
			switch {
			case err != nil:
				hostsIssues = append(hostsIssues, err.Error())
			case !found:
				hostsIssues = append(hostsIssues, b.hostsPath+" missing managed block "+string(BlockID))
			case body != b.hostsBlock.Body:
				hostsIssues = append(hostsIssues, b.hostsPath+" managed block differs from plan")
			}
			if err := CheckHostsConflicts(string(st.Data), b.cfg.Hostname); err != nil {
				hostsIssues = append(hostsIssues, err.Error())
			}
		}
		checks = append(checks, contract.CheckResult{
			Name:   CheckHostsBlock,
			OK:     len(hostsIssues) == 0,
			Detail: detailOrOK(hostsIssues),
		})
	}

	outcome := contract.OutcomeVerified
	if len(stateIssues) > 0 || len(hostsIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

type pendingStateRestore struct {
	key   contract.StateKey
	value string
	unset bool
}

// Revert pre-validates post-apply drift and all required backups (both file
// backups, recorded metadata, and parsed hostname state snapshots) BEFORE
// mutating anything, then restores /etc/hosts and only the hostname keys
// changed by Apply. It is retry-safe and idempotent if interrupted mid-revert.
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
	prov := u.host.HostnameProvider()
	osName := u.host.OS()

	preloaded := make(map[contract.BackupRef][]byte, len(r.Changes))
	preloadedMeta := make(map[contract.BackupRef]FileMetadata, len(r.Changes))
	alreadyDone := make([]bool, len(r.Changes))
	var parsedSnap *parsedHostnameSnapshot
	var pendingStates []pendingStateRestore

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
		case contract.ActionSet:
			if !strings.HasPrefix(ch.Target, hostnameTargetPrefix) {
				continue
			}
			if prov == nil {
				return fmt.Errorf("revert %s: %w: no hostname provider configured", u.ID(), ErrInvalidConfig)
			}
			if reader == nil {
				return fmt.Errorf("revert %s: %w: no backup reader for %s", u.ID(), ErrBackupMissing, ch.Target)
			}
			snapBytes, ok := reader.Backup(ch.Backup)
			if !ok {
				return fmt.Errorf("revert %s: %w: state snapshot %s for %s", u.ID(), ErrBackupMissing, ch.Backup, ch.Target)
			}
			snap, err := parseHostnameSnapshot(osName, snapBytes)
			if err != nil {
				return fmt.Errorf("revert %s: validate snapshot %s: %w", u.ID(), ch.Backup, err)
			}
			if parsedSnap == nil {
				parsedSnap = &snap
			}
			key := contract.StateKey(strings.TrimPrefix(ch.Target, hostnameTargetPrefix))
			origVal, unset, exists := parsedSnap.lookup(key)
			if !exists {
				return fmt.Errorf("revert %s: %w: unsupported hostname key %q", u.ID(), ErrInvalidConfig, key)
			}
			if ch.Before != "" && digestBytes([]byte(origVal)) != ch.Before {
				return fmt.Errorf("revert %s: %w: snapshot value for %s does not match receipt before digest", u.ID(), ErrChecksumMismatch, ch.Target)
			}
			cur, err := prov.Read(ctx, key)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), key, err)
			}
			if cur.Value == origVal {
				alreadyDone[i] = true
				continue
			}
			if ch.After != "" && digestBytes([]byte(cur.Value)) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			pendingStates = append(pendingStates, pendingStateRestore{
				key:   key,
				value: origVal,
				unset: unset,
			})
		case contract.ActionNone, contract.ActionRemove:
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
		case contract.ActionSet, contract.ActionNone, contract.ActionRemove:
		}
	}

	if len(pendingStates) > 0 {
		if err := restoreChangedHostnameKeys(ctx, u.host, prov, pendingStates); err != nil {
			return fmt.Errorf("revert %s: %w", u.ID(), err)
		}
	}
	return nil
}

type linuxHostnameSnapshotWire struct {
	Version   int    `json:"version"`
	Static    string `json:"static"`
	Pretty    string `json:"pretty"`
	Transient string `json:"transient"`
}

type darwinHostnameSnapshotWire struct {
	Version       int     `json:"version"`
	Host          *string `json:"host_name"`
	Computer      *string `json:"computer_name"`
	LocalHostName *string `json:"local_host_name"`
}

type parsedHostnameSnapshot struct {
	values map[contract.StateKey]string
	unset  map[contract.StateKey]bool
}

func (p parsedHostnameSnapshot) lookup(key contract.StateKey) (val string, unset, ok bool) {
	v, exists := p.values[key]
	if !exists {
		return "", false, false
	}
	return v, p.unset[key], true
}

func parseHostnameSnapshot(osName string, data []byte) (parsedHostnameSnapshot, error) {
	if osName == OSLinux {
		var wire linuxHostnameSnapshotWire
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&wire); err != nil {
			return parsedHostnameSnapshot{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
		}
		if wire.Version != hostnameSnapshotVer {
			return parsedHostnameSnapshot{}, fmt.Errorf("%w: unsupported linux snapshot version %d", platform.ErrCorruptSnapshot, wire.Version)
		}
		if wire.Static != "" {
			if err := platform.ValidateHostnameStatic(wire.Static); err != nil {
				return parsedHostnameSnapshot{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
			}
		}
		if wire.Pretty != "" {
			if err := platform.ValidateHostnamePretty(wire.Pretty); err != nil {
				return parsedHostnameSnapshot{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
			}
		}
		if wire.Transient != "" {
			if err := platform.ValidateHostnameStatic(wire.Transient); err != nil {
				return parsedHostnameSnapshot{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
			}
		}
		return parsedHostnameSnapshot{
			values: map[contract.StateKey]string{
				platform.HostnameKeyStatic:    wire.Static,
				platform.HostnameKeyPretty:    wire.Pretty,
				platform.HostnameKeyTransient: wire.Transient,
			},
			unset: map[contract.StateKey]bool{
				platform.HostnameKeyStatic:    wire.Static == "",
				platform.HostnameKeyTransient: wire.Transient == "",
			},
		}, nil
	}

	var wire darwinHostnameSnapshotWire
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return parsedHostnameSnapshot{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if wire.Version != hostnameSnapshotVer {
		return parsedHostnameSnapshot{}, fmt.Errorf("%w: unsupported darwin snapshot version %d", platform.ErrCorruptSnapshot, wire.Version)
	}
	vals := map[contract.StateKey]string{
		platform.HostnameKeyStatic: "",
		platform.HostnameKeyPretty: "",
		platform.HostnameKeyLocal:  "",
	}
	unset := map[contract.StateKey]bool{}
	if wire.Host == nil {
		unset[platform.HostnameKeyStatic] = true
	} else {
		if err := platform.ValidateHostnameStatic(*wire.Host); err != nil {
			return parsedHostnameSnapshot{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
		}
		vals[platform.HostnameKeyStatic] = *wire.Host
	}
	if wire.Computer == nil {
		unset[platform.HostnameKeyPretty] = true
	} else {
		if *wire.Computer != "" {
			if err := platform.ValidateHostnamePretty(*wire.Computer); err != nil {
				return parsedHostnameSnapshot{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
			}
		}
		vals[platform.HostnameKeyPretty] = *wire.Computer
	}
	if wire.LocalHostName == nil {
		unset[platform.HostnameKeyLocal] = true
	} else {
		if err := platform.ValidateHostnameLabel(*wire.LocalHostName); err != nil {
			return parsedHostnameSnapshot{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
		}
		vals[platform.HostnameKeyLocal] = *wire.LocalHostName
	}
	return parsedHostnameSnapshot{values: vals, unset: unset}, nil
}

func receiptHasHostnameChanges(rec contract.Receipt) bool {
	for _, ch := range rec.Changes {
		if strings.HasPrefix(ch.Target, hostnameTargetPrefix) && ch.After != "" {
			return true
		}
	}
	return false
}

func restoreChangedHostnameKeys(ctx context.Context, host Host, prov contract.StateProvider, pending []pendingStateRestore) error {
	for i := len(pending) - 1; i >= 0; i-- {
		p := pending[i]
		if (p.unset || p.value == "") && p.key != platform.HostnameKeyPretty {
			if err := host.ClearHostnameKey(ctx, p.key); err != nil {
				return fmt.Errorf("clear %s: %w", p.key, err)
			}
			continue
		}
		if err := prov.Write(ctx, p.key, contract.State{Value: p.value}); err != nil {
			return fmt.Errorf("restore %s: %w", p.key, err)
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

type stateDigestItem struct {
	Key    contract.StateKey `json:"key"`
	Before string            `json:"before"`
	Want   string            `json:"want"`
}

type planDigestPayload struct {
	OS                string            `json:"os"`
	HostsPath         string            `json:"hosts_path"`
	States            []stateDigestItem `json:"states"`
	HostsBeforeExists bool              `json:"hosts_before_exists"`
	HostsBeforeData   []byte            `json:"hosts_before_data"`
	HostsAfterData    []byte            `json:"hosts_after_data"`
	Changes           []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	items := make([]stateDigestItem, len(b.states))
	for i, s := range b.states {
		items[i] = stateDigestItem{Key: s.key, Before: s.before, Want: s.want}
	}
	payload := planDigestPayload{
		OS:                b.osName,
		HostsPath:         b.hostsPath,
		States:            items,
		HostsBeforeExists: b.hostsBefore.Exists,
		HostsBeforeData:   b.hostsBefore.Data,
		HostsAfterData:    b.hostsAfter,
		Changes:           b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("machine-identity-" + hexSum[:16]), contract.Digest(hexSum)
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
