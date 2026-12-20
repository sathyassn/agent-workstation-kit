package browsertunnel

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
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	maxCachedPlans   = 32
	userFilePerm     = fs.FileMode(0o644)
	sshConfigPerm    = fs.FileMode(0o600)
	blockBeginPrefix = "# >>> "
	blockEndPrefix   = "# <<< "
)

// Check names reported by Verify.
const (
	CheckAliasFile   contract.CheckName = "browser_tunnel.alias_file"
	CheckZshenvHook  contract.CheckName = "browser_tunnel.zshenv_hook"
	CheckSSHInclude  contract.CheckName = "browser_tunnel.ssh_include"
	CheckSSHHostFile contract.CheckName = "browser_tunnel.ssh_host_file"
	CheckTopology    contract.CheckName = "browser_tunnel.topology"
)

// BackupReader exposes verified backup bytes during Revert.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// BackupMetaReader exposes recorded file mode and owner metadata during Revert.
type BackupMetaReader interface {
	BackupMode(ref contract.BackupRef) (fs.FileMode, bool)
	BackupOwner(ref contract.BackupRef) (contract.Owner, bool)
}

// FileState is a read-only snapshot of a managed user file.
type FileState struct {
	Exists   bool
	Regular  bool
	Symlink  bool
	Mode     fs.FileMode
	HasOwner bool
	Owner    contract.Owner
	Data     []byte
}

// Host abstracts OS paths and filesystem reads for the browser-tunnel unit.
type Host interface {
	OS() string
	HomeDir() string
	RunDir() string
	AliasFilePath() string
	ZshenvPath() string
	HookBinaryPath() string
	SSHConfigPath() string
	SSHWorkstationsPath() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
}

// OSHost is the default Host implementation.
type OSHost struct {
	osName              string
	homeDir             string
	runDir              string
	zshenvPath          string
	hookBinaryPath      string
	sshConfigPath       string
	sshWorkstationsPath string
	owner               *contract.Owner
}

// Option customises an OSHost.
type Option func(*OSHost)

// WithHomeDir overrides the user home directory (for tests).
func WithHomeDir(dir string) Option {
	return func(h *OSHost) { h.homeDir = dir }
}

// WithRunDir overrides the tunnel run directory.
func WithRunDir(dir string) Option {
	return func(h *OSHost) { h.runDir = dir }
}

// WithOwner overrides the default file owner.
func WithOwner(owner contract.Owner) Option {
	return func(h *OSHost) {
		o := owner
		h.owner = &o
	}
}

// NewOSHost constructs an OSHost for osName (OSLinux or OSMacOS).
func NewOSHost(osName string, opts ...Option) *OSHost {
	home, _ := os.UserHomeDir()
	h := &OSHost{
		osName:  osName,
		homeDir: home,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	if h.runDir == "" {
		if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" && osName == OSLinux {
			h.runDir = filepath.Join(xdg, "agent-workstation-kit", "tunnel")
		} else {
			h.runDir = filepath.Join(h.homeDir, ".local", "state", "agent-workstation-kit", "run", "agent-workstation-kit", "tunnel")
		}
	}
	if h.zshenvPath == "" {
		h.zshenvPath = filepath.Join(h.homeDir, ".zshenv")
	}
	if h.hookBinaryPath == "" {
		h.hookBinaryPath = filepath.Join(h.homeDir, ".local", "bin", "wskit-browser-hook")
	}
	if h.sshConfigPath == "" {
		h.sshConfigPath = filepath.Join(h.homeDir, ".ssh", "config")
	}
	if h.sshWorkstationsPath == "" {
		h.sshWorkstationsPath = filepath.Join(h.homeDir, ".ssh", "config.d", "agent-workstations")
	}
	return h
}

// OS returns the host operating system name.
func (h *OSHost) OS() string { return h.osName }

// HomeDir returns the user home directory.
func (h *OSHost) HomeDir() string { return h.homeDir }

// RunDir returns the tunnel run directory.
func (h *OSHost) RunDir() string { return h.runDir }

// AliasFilePath returns the workstation alias file path inside RunDir.
func (h *OSHost) AliasFilePath() string { return filepath.Join(h.runDir, "alias") }

// ZshenvPath returns ~/.zshenv.
func (h *OSHost) ZshenvPath() string { return h.zshenvPath }

// HookBinaryPath returns ~/.local/bin/wskit-browser-hook.
func (h *OSHost) HookBinaryPath() string { return h.hookBinaryPath }

// SSHConfigPath returns ~/.ssh/config.
func (h *OSHost) SSHConfigPath() string { return h.sshConfigPath }

// SSHWorkstationsPath returns ~/.ssh/config.d/agent-workstations.
func (h *OSHost) SSHWorkstationsPath() string { return h.sshWorkstationsPath }

// Owner returns the executing user's UID:GID (or injected test owner).
func (h *OSHost) Owner(context.Context) (contract.Owner, error) {
	if h.owner != nil {
		return *h.owner, nil
	}
	return contract.Owner{UID: os.Getuid(), GID: os.Getgid()}, nil
}

// ReadFile inspects path without following symlinks and records mode + owner.
func (h *OSHost) ReadFile(_ context.Context, path string) (FileState, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileState{Exists: false}, nil
		}
		return FileState{}, fmt.Errorf("lstat %s: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return FileState{Exists: true, Symlink: true, Mode: fi.Mode().Perm()}, nil
	}
	if !fi.Mode().IsRegular() {
		return FileState{Exists: true, Regular: false, Mode: fi.Mode().Perm()}, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // configured user file path inspected after lstat
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st := FileState{
		Exists:  true,
		Regular: true,
		Mode:    fi.Mode().Perm(),
		Data:    data,
	}
	if sys, ok := fi.Sys().(*syscall.Stat_t); ok && sys != nil {
		st.HasOwner = true
		st.Owner = contract.Owner{UID: int(sys.Uid), GID: int(sys.Gid)}
	}
	return st, nil
}

type plannedFile struct {
	path   string
	before FileState
	want   []byte
	perm   fs.FileMode
}

type planBundle struct {
	skipped    bool
	skipReason string
	cfg        Config
	files      []plannedFile
	notices    []string
	changes    []contract.Change
}

// TunnelUnit implements contract.Unit for contract.UnitBrowserTunnel
// (EPC-006, SPC-002) using a Host abstraction for alias, hook, and SSH files.
type TunnelUnit struct {
	host    Host
	mu      sync.Mutex
	plans   map[contract.PlanID]planBundle
	order   []contract.PlanID
	applied *planBundle
}

var _ contract.Unit = (*TunnelUnit)(nil)

// NewTunnelUnit constructs a browser-tunnel TunnelUnit backed by host.
func NewTunnelUnit(host Host) *TunnelUnit {
	return &TunnelUnit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitBrowserTunnel.
func (u *TunnelUnit) ID() contract.UnitID { return contract.UnitBrowserTunnel }

// Describe declares owned user paths for Linux (workstation hook + alias) or
// macOS (client SSH config include + workstations file).
func (u *TunnelUnit) Describe(context.Context) (contract.Description, error) {
	paths := []string{u.host.AliasFilePath(), u.host.ZshenvPath()}
	if u.host.OS() == OSMacOS {
		paths = []string{u.host.SSHConfigPath(), u.host.SSHWorkstationsPath()}
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeUser,
		DependsOn:      []contract.UnitID{},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     paths,
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports live applied status and drift from disk (comparing exact
// bytes against the last applied bundle when present, or checking live managed
// files/markers on a fresh Unit instance).
func (u *TunnelUnit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if applied := u.getApplied(); applied != nil {
		if applied.skipped {
			return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}}, nil
		}
		var drift []string
		for _, f := range applied.files {
			cur, err := u.host.ReadFile(ctx, f.path)
			if err != nil {
				return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
			}
			if !cur.Exists || !cur.Regular || cur.Symlink {
				drift = append(drift, f.path+" missing or not a regular file")
				continue
			}
			if !bytes.Equal(cur.Data, f.want) {
				drift = append(drift, f.path+" content drifted from applied config")
			}
		}
		if drift == nil {
			drift = []string{}
		}
		return contract.Status{Unit: u.ID(), Applied: len(drift) == 0, Drift: drift}, nil
	}

	// Fresh Unit instance: derive live status from disk.
	var drift []string
	if u.host.OS() == OSLinux {
		aliasCur, err := u.host.ReadFile(ctx, u.host.AliasFilePath())
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		zshenvCur, err := u.host.ReadFile(ctx, u.host.ZshenvPath())
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		hasAlias := aliasCur.Exists && aliasCur.Regular && !aliasCur.Symlink && strings.TrimSpace(string(aliasCur.Data)) != ""
		hasBlock := zshenvCur.Exists && zshenvCur.Regular && !zshenvCur.Symlink && hasExactManagedBlock(zshenvCur.Data, BlockIDZshenvHook)
		if !hasAlias && !hasBlock {
			return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}}, nil
		}
		if !hasAlias {
			drift = append(drift, u.host.AliasFilePath()+" missing or empty")
		}
		if !hasBlock {
			drift = append(drift, u.host.ZshenvPath()+" missing browser-tunnel hook block")
		}
		if drift == nil {
			drift = []string{}
		}
		return contract.Status{Unit: u.ID(), Applied: len(drift) == 0, Drift: drift}, nil
	}

	sshCur, err := u.host.ReadFile(ctx, u.host.SSHConfigPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	wsCur, err := u.host.ReadFile(ctx, u.host.SSHWorkstationsPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	hasInclude := sshCur.Exists && sshCur.Regular && !sshCur.Symlink && hasExactManagedBlock(sshCur.Data, BlockIDSSHInclude)
	hasWS := wsCur.Exists && wsCur.Regular && !wsCur.Symlink && len(bytes.TrimSpace(wsCur.Data)) > 0
	if !hasInclude && !hasWS {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}}, nil
	}
	if !hasInclude {
		drift = append(drift, u.host.SSHConfigPath()+" missing browser-tunnel Include block")
	}
	if !hasWS {
		drift = append(drift, u.host.SSHWorkstationsPath()+" missing or empty")
	}
	if drift == nil {
		drift = []string{}
	}
	return contract.Status{Unit: u.ID(), Applied: len(drift) == 0, Drift: drift}, nil
}

// Plan validates settings, skips on separate-agent topology (AC-10), checks
// parent directories, and computes file changes for Linux (workstation hook +
// alias) or macOS (client SSH config only).
func (u *TunnelUnit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	// AC-10 & SPC-002: separate agent account is skipped at Plan time with reason.
	if in.Topology == contract.TopologySeparate {
		reason := "browser-tunnel skipped on separate-agent topology: the hook store is private to the agent account while fetch runs as the human over SSH (recorded capability gap, SPC-002)"
		skipped := contract.OutcomeSkipped
		changes := []contract.Change{
			{Target: "notice:" + reason, Action: contract.ActionNone, Risk: contract.RiskLow},
		}
		b := planBundle{
			skipped:    true,
			skipReason: reason,
			notices:    []string{reason},
			changes:    slices.Clone(changes),
		}
		planID, planDigest := computePlanID(b)
		u.cachePlan(planID, b)
		return contract.Plan{
			ID:          planID,
			Unit:        u.ID(),
			Digest:      planDigest,
			Changes:     changes,
			NonDefaults: []contract.ConfigKey{},
			BlockedBy:   []string{},
			CannotUndo:  []string{},
			Outcome:     &skipped,
		}, nil
	}

	osName := u.host.OS()
	cfg, nonDefaults, err := ParseConfig(osName, in.Config, u.host.HookBinaryPath())
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}

	var blockers []string
	var files []plannedFile
	var notices []string

	if osName == OSLinux {
		aliasPath := u.host.AliasFilePath()
		zshenvPath := u.host.ZshenvPath()
		// Check ~/.zshenv parent dir (must exist); runDir is created 0700 on Apply.
		if bMsg, err := checkParentDir(ctx, u.host, filepath.Dir(zshenvPath)); err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		} else if bMsg != "" {
			blockers = append(blockers, bMsg)
		}
		// Finding 7: Refuse Plan until the hook binary/symlink exists so BROWSER never points to a missing executable.
		hookSt, err := u.host.ReadFile(ctx, cfg.HookBinary)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if !hookSt.Exists {
			blockers = append(blockers, cfg.HookBinary+" does not exist (install wskit-browser-hook symlink first)")
		}

		aliasBefore, err := u.host.ReadFile(ctx, aliasPath)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if aliasBefore.Exists && (aliasBefore.Symlink || !aliasBefore.Regular) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, aliasPath)
		}
		zshenvBefore, err := u.host.ReadFile(ctx, zshenvPath)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if zshenvBefore.Exists && (zshenvBefore.Symlink || !zshenvBefore.Regular) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, zshenvPath)
		}

		aliasWant := []byte(cfg.Alias + "\n")
		zshenvWant := upsertManagedBlock(zshenvBefore.Data, BlockIDZshenvHook, RenderZshenvHookBlock(cfg.HookBinary), false)
		files = []plannedFile{
			{path: aliasPath, before: aliasBefore, want: aliasWant, perm: secretFilePerm},
			{path: zshenvPath, before: zshenvBefore, want: zshenvWant, perm: userFilePerm},
		}
	} else {
		// macOS: client side only (host entries + top Include line); workstation hook skipped (SPC-002).
		notices = append(notices, "macOS applies the client side only (SSH host entries); the workstation BROWSER hook is Linux-only and skipped (SPC-002)")
		sshCfgPath := u.host.SSHConfigPath()
		wsPath := u.host.SSHWorkstationsPath()
		for _, dir := range []string{filepath.Dir(sshCfgPath), filepath.Dir(wsPath)} {
			if bMsg, err := checkParentDir(ctx, u.host, dir); err != nil {
				return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
			} else if bMsg != "" {
				blockers = append(blockers, bMsg)
			}
		}
		sshBefore, err := u.host.ReadFile(ctx, sshCfgPath)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if sshBefore.Exists && (sshBefore.Symlink || !sshBefore.Regular) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, sshCfgPath)
		}
		wsBefore, err := u.host.ReadFile(ctx, wsPath)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if wsBefore.Exists && (wsBefore.Symlink || !wsBefore.Regular) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, wsPath)
		}

		includeBlock := fmt.Sprintf("Include %q\n", wsPath)
		sshWant := upsertManagedBlock(sshBefore.Data, BlockIDSSHInclude, includeBlock, true)
		wsWant := upsertManagedBlock(wsBefore.Data, contract.BlockID("wskit-host-"+cfg.Alias), fmt.Sprintf("Host %s\n  ForwardAgent no\n", cfg.Alias), false)
		files = []plannedFile{
			{path: wsPath, before: wsBefore, want: wsWant, perm: sshConfigPerm},
			{path: sshCfgPath, before: sshBefore, want: sshWant, perm: sshConfigPerm},
		}
	}

	var changes []contract.Change
	for _, f := range files {
		changes = append(changes, fileChange(f.path, f.before, f.want))
	}
	for _, n := range notices {
		changes = append(changes, contract.Change{Target: "notice:" + n, Action: contract.ActionNone, Risk: contract.RiskLow})
	}
	if blockers == nil {
		blockers = []string{}
	}

	b := planBundle{
		cfg:     cfg,
		files:   files,
		notices: notices,
		changes: slices.Clone(changes),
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

// Apply writes the planned files via tx.WriteFile (or emits the skip notice on
// separate-agent topology) and records the applied bundle for Status.
func (u *TunnelUnit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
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
	if b.skipped {
		tx.Emit(contract.Event{Kind: contract.EventWarning, Unit: u.ID(), Text: b.skipReason})
		u.setApplied(b)
		return nil
	}

	if b.cfg.OS == OSLinux {
		hookSt, err := u.host.ReadFile(ctx, b.cfg.HookBinary)
		if err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		if !hookSt.Exists {
			return fmt.Errorf("apply %s: %w: %s does not exist", u.ID(), ErrInvalidConfig, b.cfg.HookBinary)
		}
	}

	for _, f := range b.files {
		if err := verifyPreApplyState(ctx, u.host, f.path, f.before); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}
	defaultOwner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}
	if b.cfg.OS == OSLinux {
		if err := ensureSecureRunDir(u.host.RunDir()); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}

	for _, f := range b.files {
		if f.before.Exists && bytes.Equal(f.before.Data, f.want) {
			continue
		}
		perm := f.perm
		if f.before.Exists && f.before.Mode != 0 {
			perm = f.before.Mode
		}
		owner := defaultOwner
		if f.before.Exists && f.before.HasOwner {
			owner = f.before.Owner
		}
		if err := tx.WriteFile(ctx, f.path, f.want, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), f.path, err)
		}
	}
	for _, n := range b.notices {
		tx.Emit(contract.Event{Kind: contract.EventWarning, Unit: u.ID(), Text: n})
	}
	u.setApplied(b)
	return nil
}

// Verify checks live files against the planned content (or returns
// OutcomeSkipped when the plan was skipped on separate-agent topology).
func (u *TunnelUnit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if b.skipped {
		return contract.Result{
			Unit:    u.ID(),
			Outcome: contract.OutcomeSkipped,
			Checks:  []contract.CheckResult{{Name: CheckTopology, OK: true, Detail: b.skipReason}},
		}, nil
	}

	var checks []contract.CheckResult
	allOK := true
	for _, f := range b.files {
		cur, err := u.host.ReadFile(ctx, f.path)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		ok := cur.Exists && cur.Regular && !cur.Symlink && bytes.Equal(cur.Data, f.want)
		detail := "ok"
		if !ok {
			allOK = false
			detail = f.path + " does not match planned content"
		}
		name := CheckAliasFile
		switch f.path {
		case u.host.ZshenvPath():
			name = CheckZshenvHook
		case u.host.SSHConfigPath():
			name = CheckSSHInclude
		case u.host.SSHWorkstationsPath():
			name = CheckSSHHostFile
		}
		checks = append(checks, contract.CheckResult{Name: name, OK: ok, Detail: detail})
	}
	outcome := contract.OutcomeVerified
	if !allOK {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert validates r.Unit, pre-validates all backups and drift before mutating
// anything, restores or removes managed files with original mode/owner, and
// supports interrupted-revert resume (AC-7).
func (u *TunnelUnit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() {
		return fmt.Errorf("revert %s: %w: receipt belongs to unit %q", u.ID(), ErrInvalidConfig, r.Unit)
	}
	if len(r.Changes) == 0 {
		return nil
	}

	defaultOwner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}
	reader, _ := tx.(BackupReader)
	metaReader, _ := tx.(BackupMetaReader)

	preloaded := make(map[contract.BackupRef][]byte, len(r.Changes))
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
			perm := userFilePerm
			fileOwner := defaultOwner
			cur, curErr := u.host.ReadFile(ctx, ch.Target)
			if metaReader != nil {
				if m, ok := metaReader.BackupMode(ch.Backup); ok && m != 0 {
					perm = m
				} else if curErr == nil && cur.Exists && cur.Regular && cur.Mode != 0 {
					perm = cur.Mode
				}
				if o, ok := metaReader.BackupOwner(ch.Backup); ok {
					fileOwner = o
				} else if curErr == nil && cur.Exists && cur.HasOwner {
					fileOwner = cur.Owner
				}
			} else if curErr == nil && cur.Exists && cur.Regular {
				if cur.Mode != 0 {
					perm = cur.Mode
				}
				if cur.HasOwner {
					fileOwner = cur.Owner
				}
			}
			if err := tx.WriteFile(ctx, ch.Target, preloaded[ch.Backup], perm, fileOwner); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}
	return nil
}

func checkParentDir(ctx context.Context, host Host, dir string) (string, error) {
	st, err := host.ReadFile(ctx, dir)
	if err != nil {
		return "", fmt.Errorf("read parent dir %s: %w", dir, err)
	}
	if !st.Exists {
		return dir + " directory does not exist", nil
	}
	if st.Symlink || st.Regular {
		return "", fmt.Errorf("%w: %s is not a directory", ErrInvalidConfig, dir)
	}
	return "", nil
}

func upsertManagedBlock(existing []byte, id contract.BlockID, body string, prepend bool) []byte {
	beginMarker := blockBeginPrefix + string(id)
	endMarker := blockEndPrefix + string(id)
	blockLines := []string{beginMarker}
	blockLines = append(blockLines, strings.Split(strings.TrimRight(body, "\n"), "\n")...)
	blockLines = append(blockLines, endMarker)

	if len(existing) == 0 {
		return []byte(strings.Join(blockLines, "\n") + "\n")
	}
	src := strings.TrimSuffix(string(existing), "\n")
	lines := strings.Split(src, "\n")
	startIdx := -1
	endIdx := -1
	for i, line := range lines {
		if startIdx < 0 && line == beginMarker {
			startIdx = i
			continue
		}
		if startIdx >= 0 && line == endMarker {
			endIdx = i
			break
		}
	}
	if startIdx >= 0 && endIdx > startIdx {
		out := make([]string, 0, len(lines)-(endIdx-startIdx+1)+len(blockLines))
		out = append(out, lines[:startIdx]...)
		out = append(out, blockLines...)
		out = append(out, lines[endIdx+1:]...)
		return []byte(strings.Join(out, "\n") + "\n")
	}
	if prepend {
		out := make([]string, 0, len(blockLines)+len(lines))
		out = append(out, blockLines...)
		out = append(out, lines...)
		return []byte(strings.Join(out, "\n") + "\n")
	}
	out := make([]string, 0, len(lines)+len(blockLines))
	out = append(out, lines...)
	out = append(out, blockLines...)
	return []byte(strings.Join(out, "\n") + "\n")
}

func hasExactManagedBlock(data []byte, id contract.BlockID) bool {
	beginMarker := blockBeginPrefix + string(id)
	endMarker := blockEndPrefix + string(id)
	foundBegin := false
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if !foundBegin && line == beginMarker {
			foundBegin = true
			continue
		}
		if foundBegin && line == endMarker {
			return true
		}
	}
	return false
}

func (u *TunnelUnit) cachePlan(id contract.PlanID, b planBundle) {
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

func (u *TunnelUnit) lookup(id contract.PlanID) (planBundle, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.plans[id]
	if !ok {
		return planBundle{}, fmt.Errorf("%w: %s", ErrPlanUnknown, id)
	}
	return b, nil
}

func (u *TunnelUnit) setApplied(b planBundle) {
	u.mu.Lock()
	defer u.mu.Unlock()
	copied := b
	u.applied = &copied
}

func (u *TunnelUnit) getApplied() *planBundle {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.applied == nil {
		return nil
	}
	copied := *u.applied
	return &copied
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
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || cur.Symlink != planned.Symlink ||
		(cur.Exists && cur.Mode != planned.Mode) ||
		(cur.Exists && cur.HasOwner && planned.HasOwner && cur.Owner != planned.Owner) ||
		!bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

type planDigestPayload struct {
	Skipped    bool              `json:"skipped"`
	SkipReason string            `json:"skip_reason"`
	OS         string            `json:"os"`
	Alias      string            `json:"alias"`
	TimeoutSec int               `json:"timeout_sec"`
	HookBinary string            `json:"hook_binary"`
	Changes    []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	payload := planDigestPayload{
		Skipped:    b.skipped,
		SkipReason: b.skipReason,
		OS:         b.cfg.OS,
		Alias:      b.cfg.Alias,
		TimeoutSec: b.cfg.TimeoutSeconds,
		HookBinary: b.cfg.HookBinary,
		Changes:    b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("browsertunnel-" + hexSum[:16]), contract.Digest(hexSum)
}

func digestBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}
