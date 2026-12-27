package shell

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
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	osLinux = "linux"
	osMacOS = "macos"

	filePerm        = fs.FileMode(0o644)
	planIDPrefix    = "shell-"
	planIDDigestLen = 16
)

// Verify check names (EPC-008).
const (
	CheckZshrcBlock  contract.CheckName = "zshrc-managed-block"
	CheckClaudeGuard contract.CheckName = "claudecode-shell-guard"
	CheckPluginsFile contract.CheckName = "zsh-plugins-file"
)

// BackupReader is the transaction view Revert uses to restore pre-apply files
// byte-for-byte from durable backups.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// FileState is the read-only metadata and content of one host file.
type FileState struct {
	Exists  bool
	Regular bool
	Symlink bool
	Mode    fs.FileMode
	Data    []byte
}

// Host is the read-only host view the shell unit needs.
type Host interface {
	OS() string
	HomeDir() string
	ReadFile(ctx context.Context, path string) (FileState, error)
	DirExists(ctx context.Context, dir string) (bool, error)
	Owner(ctx context.Context) (contract.Owner, error)
}

// OSHost is a Host backed by the local filesystem for one user home directory.
type OSHost struct {
	osName  string
	homeDir string
	owner   contract.Owner
}

// NewOSHost constructs an OSHost for osName ("linux" or "macos") and homeDir.
func NewOSHost(osName, homeDir string) *OSHost {
	return &OSHost{
		osName:  osName,
		homeDir: filepath.Clean(homeDir),
		owner:   contract.Owner{UID: os.Getuid(), GID: os.Getgid()},
	}
}

// OS returns the host OS name.
func (h *OSHost) OS() string { return h.osName }

// HomeDir returns the target account's home directory.
func (h *OSHost) HomeDir() string { return h.homeDir }

// ReadFile reads path without following symlinks.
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
	mode := info.Mode()
	if mode&os.ModeSymlink != 0 {
		return FileState{Exists: true, Symlink: true, Mode: mode.Perm()}, nil
	}
	if !mode.IsRegular() {
		return FileState{Exists: true, Regular: false, Mode: mode.Perm()}, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // declared user dotfile
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	return FileState{Exists: true, Regular: true, Mode: mode.Perm(), Data: data}, nil
}

// DirExists reports whether dir exists as a real directory.
func (h *OSHost) DirExists(ctx context.Context, dir string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("stat dir %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("lstat dir %s: %w", dir, err)
	}
	return info.IsDir(), nil
}

// Owner returns the numeric owner for written dotfiles.
func (h *OSHost) Owner(ctx context.Context) (contract.Owner, error) {
	if err := ctx.Err(); err != nil {
		return contract.Owner{}, fmt.Errorf("owner: %w", err)
	}
	return h.owner, nil
}

// Report is the plan explanation for the shell unit.
type Report struct {
	OS          string
	PromptMode  PromptMode
	ZshrcPath   string
	PluginsPath string
	GuardVars   []string
}

type build struct {
	os            string
	promptMode    PromptMode
	nonDefaults   []contract.ConfigKey
	zshrcPath     string
	zshrcBlock    contract.ManagedBlock
	ownHistory    bool // the block sets the history: wskit made the file
	earlierBlock  bool // the file holds the block of earlier versions
	zshrcAction   contract.ChangeAction
	zshrcBefore   contract.Digest
	zshrcAfter    contract.Digest
	pluginsPath   string
	pluginsData   []byte
	pluginsAction contract.ChangeAction
	pluginsBefore contract.Digest
	pluginsPerm   fs.FileMode
	blocked       []string
}

// Unit implements contract.Unit for contract.UnitShell (EPC-008).
type Unit struct {
	host Host

	mu      sync.Mutex
	planned map[contract.PlanID]*build
}

var _ contract.Unit = (*Unit)(nil)

// New returns a shell unit backed by host.
func New(host Host) *Unit {
	return &Unit{host: host, planned: map[contract.PlanID]*build{}}
}

// ID returns contract.UnitShell.
func (u *Unit) ID() contract.UnitID { return contract.UnitShell }

// Describe declares the user scope and ~/.zshrc + ~/.zsh_plugins.txt paths.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	home := u.host.HomeDir()
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeUser,
		DependsOn:      []contract.UnitID{contract.UnitAccounts},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{filepath.Join(home, ZshrcFilename), filepath.Join(home, PluginsFilename)},
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Explain returns the shell prompt mode and CLAUDECODE guard summary.
func (u *Unit) Explain(ctx context.Context, in contract.Inputs) (Report, error) {
	b, err := u.build(ctx, in)
	if err != nil {
		return Report{}, fmt.Errorf("explain %s: %w", u.ID(), err)
	}
	return Report{
		OS:          b.os,
		PromptMode:  b.promptMode,
		ZshrcPath:   b.zshrcPath,
		PluginsPath: b.pluginsPath,
		GuardVars:   []string{"CLAUDECODE", "AGENT_NONINTERACTIVE"},
	}, nil
}

// Plan previews the managed ~/.zshrc block and ~/.zsh_plugins.txt changes.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	b, err := u.build(ctx, in)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	changes := []contract.Change{
		{
			Target: b.zshrcPath,
			Action: b.zshrcAction,
			Before: b.zshrcBefore,
			After:  b.zshrcAfter,
			Risk:   contract.RiskLow,
		},
		{
			Target: b.pluginsPath,
			Action: b.pluginsAction,
			Before: b.pluginsBefore,
			After:  digestBytes(b.pluginsData),
			Risk:   contract.RiskLow,
		},
	}
	nonDefaults := b.nonDefaults
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}
	blocked := b.blocked
	if blocked == nil {
		blocked = []string{}
	}
	p := contract.Plan{
		Unit:        u.ID(),
		Changes:     changes,
		NonDefaults: nonDefaults,
		BlockedBy:   blocked,
		CannotUndo:  []string{},
	}
	d, err := planDigest(p)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	p.Digest = d
	p.ID = contract.PlanID(planIDPrefix + string(d)[:planIDDigestLen])

	u.mu.Lock()
	u.planned[p.ID] = b
	u.mu.Unlock()
	return p, nil
}

// Notes says in one sentence what the plan does with the history of zsh, when it
// changes ~/.zshrc.
func (u *Unit) Notes(_ context.Context, p contract.Plan) ([]string, error) {
	b, err := u.lookup(p.ID)
	if err != nil {
		return nil, fmt.Errorf("notes %s: %w", u.ID(), err)
	}
	if b.zshrcAction != contract.ActionCreate && b.zshrcAction != contract.ActionReplace {
		return nil, nil
	}
	note := "History: the block of wskit in " + b.zshrcPath + " sets nothing about the history, " +
		"so your history file and its entries stay as they are, and the history lines of an earlier block go out."
	if b.ownHistory {
		note = "History: " + b.zshrcPath + " is a file of wskit, so it keeps the history in a HISTFILE that you set, else in ~/.zsh_history when that file is there, " +
			"and otherwise in ~/.zsh_history.desktop or one file for each operator of agentctl."
	}
	if b.earlierBlock {
		note += " The earlier block kept it in ~/.zsh_history.desktop or one file for each operator; that file stays where it is, and nothing is moved."
		// wskit does not open ~/.zsh_history to learn whether it is there: its content
		// is none of our business, and a link or an unreadable file must not stop apply.
		if b.ownHistory {
			note += " From the next new shell on, new entries go into ~/.zsh_history when that file is there, or where your own HISTFILE says."
		} else {
			note += " wskit no longer sets HISTFILE in your own ~/.zshrc. If neither this file nor the system sets it, zsh saves no history: add HISTFILE=~/.zsh_history and SAVEHIST=10000."
		}
	}
	return []string{note}, nil
}

// Apply ensures the managed block in ~/.zshrc (preserving all foreign content
// outside markers) and writes ~/.zsh_plugins.txt.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if len(p.BlockedBy) > 0 {
		return fmt.Errorf("apply %s: %w: %v", u.ID(), ErrBlocked, p.BlockedBy)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}

	// Pre-flight drift check on both files before mutating either.
	if b.zshrcAction == contract.ActionCreate || b.zshrcAction == contract.ActionReplace {
		cur, err := u.host.ReadFile(ctx, b.zshrcPath)
		if err != nil {
			return fmt.Errorf("apply %s: read %s: %w", u.ID(), b.zshrcPath, err)
		}
		if b.zshrcAction == contract.ActionCreate && cur.Exists {
			return fmt.Errorf("apply %s: %w: %s appeared after plan", u.ID(), ErrPlanDrifted, b.zshrcPath)
		}
		if b.zshrcAction == contract.ActionReplace && (!cur.Exists || cur.Symlink || !cur.Regular || digestBytes(cur.Data) != b.zshrcBefore) {
			return fmt.Errorf("apply %s: %w: %s changed after plan", u.ID(), ErrPlanDrifted, b.zshrcPath)
		}
	}
	if b.pluginsAction == contract.ActionCreate || b.pluginsAction == contract.ActionReplace {
		cur, err := u.host.ReadFile(ctx, b.pluginsPath)
		if err != nil {
			return fmt.Errorf("apply %s: read %s: %w", u.ID(), b.pluginsPath, err)
		}
		if b.pluginsAction == contract.ActionCreate && cur.Exists {
			return fmt.Errorf("apply %s: %w: %s appeared after plan", u.ID(), ErrPlanDrifted, b.pluginsPath)
		}
		if b.pluginsAction == contract.ActionReplace && (!cur.Exists || cur.Symlink || !cur.Regular || digestBytes(cur.Data) != b.pluginsBefore) {
			return fmt.Errorf("apply %s: %w: %s changed after plan", u.ID(), ErrPlanDrifted, b.pluginsPath)
		}
	}

	if b.zshrcAction == contract.ActionCreate || b.zshrcAction == contract.ActionReplace {
		if err := tx.EnsureBlock(ctx, b.zshrcPath, b.zshrcBlock); err != nil {
			return fmt.Errorf("apply %s: ensure block in %s: %w", u.ID(), b.zshrcPath, err)
		}
	}
	if b.pluginsAction == contract.ActionCreate || b.pluginsAction == contract.ActionReplace {
		if err := tx.WriteFile(ctx, b.pluginsPath, b.pluginsData, b.pluginsPerm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.pluginsPath, err)
		}
	}
	return nil
}

// Verify checks ~/.zshrc contains the exact managed block with the CLAUDECODE
// guard and ~/.zsh_plugins.txt matches.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var blockIssues, guardIssues, pluginIssues []string
	zst, err := u.host.ReadFile(ctx, b.zshrcPath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify read %s: %w", b.zshrcPath, err)
	}
	if !zst.Exists || zst.Symlink || !zst.Regular {
		blockIssues = append(blockIssues, b.zshrcPath+" is missing or not a regular file")
		guardIssues = append(guardIssues, b.zshrcPath+" is missing")
	} else {
		body, found, err := ExtractManagedBlock(string(zst.Data))
		switch {
		case err != nil:
			blockIssues = append(blockIssues, err.Error())
			guardIssues = append(guardIssues, err.Error())
		case !found:
			blockIssues = append(blockIssues, b.zshrcPath+" is missing managed block "+string(BlockID))
			guardIssues = append(guardIssues, "managed block absent")
		default:
			if body != b.zshrcBlock.Body {
				blockIssues = append(blockIssues, b.zshrcPath+" managed block content differs from plan")
			}
			if !HasAgentShellGuard(body) {
				guardIssues = append(guardIssues, b.zshrcPath+" managed block missing CLAUDECODE interactive guard")
			}
		}
	}

	pst, err := u.host.ReadFile(ctx, b.pluginsPath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify read %s: %w", b.pluginsPath, err)
	}
	if !pst.Exists || pst.Symlink || !pst.Regular || !bytes.Equal(pst.Data, b.pluginsData) {
		pluginIssues = append(pluginIssues, b.pluginsPath+" missing or differs from embedded zsh_plugins.txt")
	}

	checks := []contract.CheckResult{
		{Name: CheckZshrcBlock, OK: len(blockIssues) == 0, Detail: detailOrOK(blockIssues)},
		{Name: CheckClaudeGuard, OK: len(guardIssues) == 0, Detail: detailOrOK(guardIssues)},
		{Name: CheckPluginsFile, OK: len(pluginIssues) == 0, Detail: detailOrOK(pluginIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(blockIssues) > 0 || len(guardIssues) > 0 || len(pluginIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates post-apply drift and all required backups BEFORE
// mutating any file, then restores ~/.zshrc and ~/.zsh_plugins.txt byte-for-byte.
// It is retry-safe and idempotent if interrupted mid-revert: a created file
// that is already absent or a replaced file that already matches its backup is
// treated as completed rather than drift.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}
	reader, _ := tx.(BackupReader)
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

// StatusWithReceipt reports Status, with no drift until the kit holds a
// verified receipt for this unit: a home the kit has not changed yet has not
// drifted from anything the kit left there. One difference counts all the same: a
// block with the marks of the kit and other contents. No finished run wrote it, so
// what is in it can be a person's, and an apply would replace it. The engine asks
// here once more when it holds the lock.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	st, err := u.Status(ctx)
	if err != nil {
		return contract.Status{}, err
	}
	if last != nil {
		return st, nil
	}
	st.Drift = []string{}
	path := filepath.Join(u.host.HomeDir(), ZshrcFilename)
	now, err := u.host.ReadFile(ctx, path)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: read %s: %w", u.ID(), path, err)
	}
	body, found, err := ExtractManagedBlock(string(now.Data))
	if err != nil || !found {
		return st, nil // without a block of its own, or with marks that Plan refuses
	}
	known, err := isKnownBody(body)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if known {
		return st, nil
	}
	st.Drift = append(st.Drift, path+" holds a block with the marks of wskit that no finished run of wskit wrote")
	return st, nil
}

// Status reports whether the live home matches the default shell baseline.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	p, err := u.Plan(ctx, contract.Inputs{Platform: contract.PlatformFacts{OS: u.host.OS()}})
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	res, err := u.Verify(ctx, p)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	var drift []string
	for _, c := range res.Checks {
		if !c.OK {
			drift = append(drift, c.Detail)
		}
	}
	return contract.Status{Unit: u.ID(), Applied: res.Outcome == contract.OutcomeVerified, Drift: drift}, nil
}

func (u *Unit) build(ctx context.Context, in contract.Inputs) (*build, error) {
	osName := in.Platform.OS
	if osName == "" {
		osName = u.host.OS()
	}
	if osName != osLinux && osName != osMacOS {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedOS, osName)
	}
	if hostOS := u.host.OS(); hostOS != "" && hostOS != osName {
		return nil, fmt.Errorf("%w: plan OS %q does not match host OS %q", ErrUnsupportedOS, osName, hostOS)
	}

	promptMode, isNonDefault, err := ParsePromptMode(in.Config)
	if err != nil {
		return nil, err
	}
	block, err := ManagedBlock(promptMode)
	if err != nil {
		return nil, err
	}
	pluginsData, err := LoadPluginsFile()
	if err != nil {
		return nil, err
	}

	home := u.host.HomeDir()
	b := &build{
		os:          osName,
		promptMode:  promptMode,
		zshrcPath:   filepath.Join(home, ZshrcFilename),
		zshrcBlock:  block,
		pluginsPath: filepath.Join(home, PluginsFilename),
		pluginsData: pluginsData,
		pluginsPerm: filePerm,
	}
	if isNonDefault {
		b.nonDefaults = []contract.ConfigKey{ConfigKeyPrompt}
	}

	homeExists, err := u.host.DirExists(ctx, home)
	if err != nil {
		return nil, fmt.Errorf("check home dir %s: %w", home, err)
	}
	if !homeExists {
		b.blocked = append(b.blocked, fmt.Sprintf("home directory %s does not exist yet", home))
		return b, nil
	}

	// Plan ~/.zshrc managed block.
	zst, err := u.host.ReadFile(ctx, b.zshrcPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", b.zshrcPath, err)
	}
	// A ~/.zshrc that wskit makes, or that holds only a block of wskit, gets the
	// history lines; the ~/.zshrc of a person does not.
	own := !zst.Exists
	if zst.Exists && zst.Regular && !zst.Symlink {
		if own, err = onlyOurBlock(string(zst.Data)); err != nil {
			return nil, err
		}
		if b.earlierBlock, err = hasEarlierBlock(string(zst.Data)); err != nil {
			return nil, err
		}
	}
	if own {
		if block, err = managedBlock(promptMode, historyOwn); err != nil {
			return nil, err
		}
		b.zshrcBlock, b.ownHistory = block, true
	}
	switch {
	case !zst.Exists:
		afterStr, err := ApplyManagedBlock("", block)
		if err != nil {
			return nil, err
		}
		b.zshrcAction = contract.ActionCreate
		b.zshrcAfter = digestBytes([]byte(afterStr))
	case zst.Symlink || !zst.Regular:
		b.blocked = append(b.blocked, b.zshrcPath+" is a symlink or not a regular file; review it by hand")
	default:
		afterStr, err := ApplyManagedBlock(string(zst.Data), block)
		if err != nil {
			b.blocked = append(b.blocked, fmt.Sprintf("%s: %v", b.zshrcPath, err))
		} else {
			b.zshrcBefore = digestBytes(zst.Data)
			b.zshrcAfter = digestBytes([]byte(afterStr))
			if afterStr == string(zst.Data) {
				b.zshrcAction = contract.ActionNone
			} else {
				b.zshrcAction = contract.ActionReplace
			}
		}
	}

	// Plan ~/.zsh_plugins.txt.
	pst, err := u.host.ReadFile(ctx, b.pluginsPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", b.pluginsPath, err)
	}
	switch {
	case !pst.Exists:
		b.pluginsAction = contract.ActionCreate
	case pst.Symlink || !pst.Regular:
		b.blocked = append(b.blocked, b.pluginsPath+" is a symlink or not a regular file; review it by hand")
	default:
		b.pluginsBefore = digestBytes(pst.Data)
		if pst.Mode != 0 {
			b.pluginsPerm = pst.Mode
		}
		if bytes.Equal(pst.Data, pluginsData) {
			b.pluginsAction = contract.ActionNone
		} else {
			b.pluginsAction = contract.ActionReplace
		}
	}

	return b, nil
}

func (u *Unit) lookup(id contract.PlanID) (*build, error) {
	u.mu.Lock()
	b, ok := u.planned[id]
	u.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownPlan, id)
	}
	return b, nil
}

func digestBytes(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func planDigest(p contract.Plan) (contract.Digest, error) {
	type canonical struct {
		Unit        contract.UnitID      `json:"unit"`
		Changes     []contract.Change    `json:"changes"`
		NonDefaults []contract.ConfigKey `json:"non_defaults"`
		BlockedBy   []string             `json:"blocked_by"`
		CannotUndo  []string             `json:"cannot_undo"`
	}
	b, err := json.Marshal(canonical{
		Unit:        p.Unit,
		Changes:     p.Changes,
		NonDefaults: p.NonDefaults,
		BlockedBy:   p.BlockedBy,
		CannotUndo:  p.CannotUndo,
	})
	if err != nil {
		return "", fmt.Errorf("marshal canonical plan: %w", err)
	}
	return digestBytes(b), nil
}

func detailOrOK(issues []string) string {
	if len(issues) == 0 {
		return "ok"
	}
	return strings.Join(issues, "; ")
}
