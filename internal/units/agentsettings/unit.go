package agentsettings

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
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Check names reported by Verify.
const (
	CheckAccount = "agent_settings.account"
	CheckFiles   = "agent_settings.files"
	CheckAgyMode = "agent_settings.agy_effective_mode"
)

const (
	filePerm       fs.FileMode = 0o600
	fullModeMask   fs.FileMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	maxCachedPlans int         = 32

	kindClaude = "claude"
	kindCodex  = "codex"
	kindGrok   = "grok"
	kindAgy    = "agy"
)

// Homes lists the agent config homes managed by this unit. The agent manager's
// own Codex runtime home is manager-owned and intentionally excluded (AC-4).
type Homes struct {
	Claude []string
	Codex  []string
	Grok   []string
	Agy    []string
}

type managedTarget struct {
	kind string
	home string
	path string
}

func (h Homes) targets() []managedTarget {
	var out []managedTarget
	add := func(kind string, homes []string, file string) {
		seen := make(map[string]bool, len(homes))
		sorted := slices.Clone(homes)
		slices.Sort(sorted)
		for _, dir := range sorted {
			clean := filepath.Clean(dir)
			if clean == "" || seen[clean] {
				continue
			}
			seen[clean] = true
			out = append(out, managedTarget{kind: kind, home: clean, path: filepath.Join(clean, file)})
		}
	}
	add(kindClaude, h.Claude, "settings.json")
	add(kindCodex, h.Codex, "config.toml")
	add(kindGrok, h.Grok, "config.toml")
	add(kindAgy, h.Agy, "settings.json")
	return out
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

// Host abstracts OS filesystem, executing user, config homes, path trust, and
// effective agy mode probing (AC-10).
type Host interface {
	OS() string
	Homes() Homes
	CurrentUser(ctx context.Context) (string, contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	VerifyPathTrust(ctx context.Context, path string) error
	EffectiveAgyMode(ctx context.Context, agyHome string) (string, error)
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

// OSHost is the default Host backed by the local OS and agent user homes.
type OSHost struct {
	goos  string
	homes Homes
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithOS overrides the reported operating system ("linux" or "darwin").
func WithOS(goos string) OSHostOption { return func(h *OSHost) { h.goos = goos } }

// WithHomes overrides the configured Claude, Codex, Grok, and agy homes.
func WithHomes(homes Homes) OSHostOption { return func(h *OSHost) { h.homes = homes } }

// NewOSHost constructs an OSHost with defaults under os.UserHomeDir().
func NewOSHost(opts ...OSHostOption) (*OSHost, error) {
	h := &OSHost{goos: runtime.GOOS}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	if len(h.homes.Claude) == 0 && len(h.homes.Codex) == 0 && len(h.homes.Grok) == 0 && len(h.homes.Agy) == 0 {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return nil, fmt.Errorf("resolve user home dir: %w", err)
		}
		h.homes = Homes{
			Claude: []string{filepath.Join(home, ".claude")},
			Codex:  []string{filepath.Join(home, ".codex")},
			Grok:   []string{filepath.Join(home, ".grok")},
			Agy:    []string{filepath.Join(home, ".gemini", "antigravity-cli")},
		}
	}
	return h, nil
}

// OS returns the target operating system.
func (h *OSHost) OS() string { return h.goos }

// Homes returns the configured agent homes.
func (h *OSHost) Homes() Homes { return h.homes }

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
	data, err := os.ReadFile(path) //nolint:gosec // owned agent settings path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

// VerifyPathTrust delegates to platform.CheckTrustedAncestors on the deepest
// existing ancestor directory of path (supporting root-owned sticky /tmp and
// refusing symlinks, group/world-writable dirs, and untrusted owners).
func (h *OSHost) VerifyPathTrust(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("verify path trust %s: %w", path, err)
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("%w: %s is not absolute", ErrUntrustedPath, path)
	}
	dir := filepath.Dir(clean)
	for {
		_, err := os.Lstat(dir)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: lstat %s: %w", ErrUntrustedPath, dir, err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if err := platform.CheckTrustedAncestors(dir); err != nil {
		return fmt.Errorf("%w: %w", ErrUntrustedPath, err)
	}
	return nil
}

// EffectiveAgyMode resolves agy's effective mode for agyHome (AC-10):
// when agy drops a saved agentMode from settings.json, agy defaults to "auto".
func (h *OSHost) EffectiveAgyMode(ctx context.Context, agyHome string) (string, error) {
	st, err := h.ReadFile(ctx, filepath.Join(agyHome, "settings.json"))
	if err != nil {
		return "", err
	}
	if !st.Exists || st.Symlink || !st.Regular {
		return agyModeAuto, nil
	}
	obj, err := parseJSONObject(st.Data)
	if err != nil {
		return "", fmt.Errorf("parse agy settings: %w", err)
	}
	if mode, ok := obj["agentMode"].(string); ok && strings.TrimSpace(mode) != "" {
		return strings.TrimSpace(mode), nil
	}
	// AC-10: agy can rewrite settings.json without agentMode and runs in auto.
	return agyModeAuto, nil
}

type plannedFile struct {
	target managedTarget
	before FileState
	after  []byte
}

type planBundle struct {
	cfg      Config
	files    []plannedFile
	blockers []string
	changes  []contract.Change
}

// Unit implements contract.Unit for contract.UnitAgentSettings (EPC-009).
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs an agent-settings Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitAgentSettings.
func (u *Unit) ID() contract.UnitID { return contract.UnitAgentSettings }

// Describe returns ScopeUser metadata matching registry/units.toml.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	targets := u.host.Homes().targets()
	owned := make([]string, 0, len(targets))
	for _, t := range targets {
		owned = append(owned, t.path)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeUser,
		DependsOn:      []contract.UnitID{contract.UnitTools},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     owned,
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports whether all managed settings files exist on the host.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	targets := u.host.Homes().targets()
	if len(targets) == 0 {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}}, nil
	}
	allPresent := true
	for _, t := range targets {
		st, err := u.host.ReadFile(ctx, t.path)
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		if !st.Exists || st.Symlink || !st.Regular {
			allPresent = false
		}
	}
	return contract.Status{Unit: u.ID(), Applied: allPresent, Drift: []string{}}, nil
}

// Plan validates config, non-root account boundary, and path trust across
// every configured home, and renders all target files without mutating disk.
// Any missing home directory is reported as an explicit Plan blocker so Plan
// and engine.Engine.Apply (backupOne) agree until EPC-005.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if _, err := verifyNonRootUser(ctx, u.host); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	cfg, nonDefaults, err := ParseConfig(in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}

	targets := u.host.Homes().targets()
	var blockers []string
	planned := make([]plannedFile, 0, len(targets))
	changes := make([]contract.Change, 0, len(targets))

	for _, t := range targets {
		if err := u.host.VerifyPathTrust(ctx, t.path); err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		dir := filepath.Dir(t.path)
		dirSt, err := u.host.ReadFile(ctx, dir)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if !dirSt.Exists {
			blockers = append(blockers, dir+" directory does not exist (create with mode 0700 before apply)")
		} else if dirSt.Symlink || !dirSt.IsDir {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a directory", u.ID(), ErrUntrustedPath, dir)
		}

		before, err := u.host.ReadFile(ctx, t.path)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if before.Exists && (before.Symlink || !before.Regular) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrUntrustedPath, t.path)
		}

		after, err := renderTarget(t.kind, before.Data, cfg)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: render %s: %w", u.ID(), t.path, err)
		}
		planned = append(planned, plannedFile{target: t, before: before, after: after})
		changes = append(changes, fileChange(t.path, before, after))
	}
	if blockers == nil {
		blockers = []string{}
	}

	b := planBundle{
		cfg:      cfg,
		files:    planned,
		blockers: slices.Clone(blockers),
		changes:  slices.Clone(changes),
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

// Apply re-verifies account boundary, path trust, and pre-apply file state,
// then writes all changed settings files atomically via tx.WriteFile.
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
	owner, err := verifyNonRootUser(ctx, u.host)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	for _, pf := range b.files {
		if err := u.host.VerifyPathTrust(ctx, pf.target.path); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		if err := verifyPreApplyFile(ctx, u.host, pf.target.path, pf.before); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}
	for _, pf := range b.files {
		if pf.before.Exists && bytes.Equal(pf.before.Data, pf.after) {
			continue
		}
		perm := filePerm
		if pf.before.Exists {
			perm = pf.before.Mode & fullModeMask
		}
		if err := tx.WriteFile(ctx, pf.target.path, pf.after, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), pf.target.path, err)
		}
	}
	return nil
}

// Verify checks non-root account boundary, all managed settings files, and
// effective agy mode across every agy home (AC-10).
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var acctIssues, fileIssues, agyIssues []string
	if _, err := verifyNonRootUser(ctx, u.host); err != nil {
		acctIssues = append(acctIssues, err.Error())
	}

	for _, pf := range b.files {
		st, err := u.host.ReadFile(ctx, pf.target.path)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		if !st.Exists || st.Symlink || !st.Regular {
			fileIssues = append(fileIssues, pf.target.path+" missing or not a regular file")
			continue
		}
		if pf.target.kind == kindAgy {
			// AC-10: agy may rewrite settings.json and drop agentMode; verify effective mode
			// and confirm the narrow AC-9 Orca allow rule is still present.
			effMode, err := u.host.EffectiveAgyMode(ctx, pf.target.home)
			if err != nil {
				agyIssues = append(agyIssues, err.Error())
			} else if effMode != b.cfg.AgyMode {
				agyIssues = append(agyIssues, fmt.Sprintf("%s effective agy mode=%q, want %q", pf.target.home, effMode, b.cfg.AgyMode))
			}
			if !strings.Contains(string(st.Data), AgyOrcaAllowRule) {
				fileIssues = append(fileIssues, pf.target.path+" missing AC-9 Orca orchestration allow rule")
			}
			continue
		}
		if !bytes.Equal(st.Data, pf.after) {
			fileIssues = append(fileIssues, pf.target.path+" differs from plan")
		}
	}

	checks := []contract.CheckResult{
		{Name: CheckAccount, OK: len(acctIssues) == 0, Detail: detailOrOK(acctIssues)},
		{Name: CheckFiles, OK: len(fileIssues) == 0, Detail: detailOrOK(fileIssues)},
		{Name: CheckAgyMode, OK: len(agyIssues) == 0, Detail: detailOrOK(agyIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(acctIssues) > 0 || len(fileIssues) > 0 || len(agyIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates all backups, metadata, and drift BEFORE mutating any
// file and restores or removes every file in reverse order (retry-safe).
// When agy has rewritten its settings.json after apply (AC-10), Revert strips
// only kit-owned keys from agy's settings.json (emitting a warning) so normal
// agy rewrites never block reverting other homes.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	defaultOwner, err := verifyNonRootUser(ctx, u.host)
	if err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	agyTargets := make(map[string]bool, len(u.host.Homes().Agy))
	for _, h := range u.host.Homes().Agy {
		agyTargets[filepath.Join(filepath.Clean(h), "settings.json")] = true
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
	agyStripped := make(map[int][]byte)

	for i, ch := range r.Changes {
		isAgy := agyTargets[filepath.Clean(ch.Target)]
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
			if cur.Symlink || !cur.Regular {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if ch.After != "" && digestBytes(cur.Data) != ch.After {
				if isAgy {
					stripped, sErr := StripKitKeysFromAgySettings(cur.Data)
					if sErr == nil {
						if bytes.Equal(stripped, cur.Data) {
							alreadyDone[i] = true
						} else {
							agyStripped[i] = stripped
						}
						continue
					}
				}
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
				if isAgy {
					restored, sErr := RestoreKitKeysFromAgyBackup(cur.Data, orig)
					if sErr == nil {
						metaMatches := true
						if meta, hasMeta := preloadedMeta[ch.Backup]; hasMeta {
							if (cur.Mode & fullModeMask) != (meta.mode & fullModeMask) {
								metaMatches = false
							}
							if cur.HasOwner && cur.Owner != meta.owner {
								metaMatches = false
							}
						}
						if bytes.Equal(restored, cur.Data) && metaMatches {
							alreadyDone[i] = true
						} else {
							agyStripped[i] = restored
						}
						continue
					}
				}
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
		if stripped, ok := agyStripped[i]; ok {
			tx.Emit(contract.Event{
				Unit: u.ID(),
				Kind: contract.EventWarning,
				Text: fmt.Sprintf("%s was rewritten by agy; restored kit-owned keys only", ch.Target),
			})
			perm := filePerm
			targetOwner := defaultOwner
			if meta, hasMeta := preloadedMeta[ch.Backup]; hasMeta {
				perm = meta.mode & fullModeMask
				targetOwner = meta.owner
			}
			if err := tx.WriteFile(ctx, ch.Target, stripped, perm, targetOwner); err != nil {
				return fmt.Errorf("revert %s: restore kit keys in %s: %w", u.ID(), ch.Target, err)
			}
			continue
		}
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

func renderTarget(kind string, existing []byte, cfg Config) ([]byte, error) {
	switch kind {
	case kindClaude:
		return RenderClaudeSettings(existing, cfg)
	case kindCodex:
		return RenderCodexConfig(existing, cfg), nil
	case kindGrok:
		return RenderGrokConfig(existing, cfg), nil
	case kindAgy:
		return RenderAgySettings(existing, cfg)
	default:
		return nil, fmt.Errorf("%w: unknown target kind %q", ErrInvalidConfig, kind)
	}
}

func verifyNonRootUser(ctx context.Context, host Host) (contract.Owner, error) {
	username, owner, err := host.CurrentUser(ctx)
	if err != nil {
		return contract.Owner{}, fmt.Errorf("current user: %w", err)
	}
	if owner.UID == 0 || strings.EqualFold(username, "root") {
		return contract.Owner{}, fmt.Errorf("%w: got %q (uid=%d)", ErrWrongAccount, username, owner.UID)
	}
	return owner, nil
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
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || cur.Symlink != planned.Symlink ||
		(cur.Mode&fullModeMask) != (planned.Mode&fullModeMask) ||
		cur.HasOwner != planned.HasOwner || cur.Owner != planned.Owner ||
		!bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

type planDigestPayload struct {
	ClaudeMode    string            `json:"claude_mode"`
	CodexApproval string            `json:"codex_approval"`
	GrokMode      string            `json:"grok_mode"`
	AgyMode       string            `json:"agy_mode"`
	Blockers      []string          `json:"blockers"`
	Changes       []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	payload := planDigestPayload{
		ClaudeMode:    b.cfg.ClaudeMode,
		CodexApproval: b.cfg.CodexApproval,
		GrokMode:      b.cfg.GrokMode,
		AgyMode:       b.cfg.AgyMode,
		Blockers:      b.blockers,
		Changes:       b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("agent-settings-" + hexSum[:16]), contract.Digest(hexSum)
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
