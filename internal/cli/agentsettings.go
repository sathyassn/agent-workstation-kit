package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

const (
	envHome                   = "HOME"
	envClaudeConfigDir        = "CLAUDE_CONFIG_DIR"
	envWskitOS                = "WSKIT_OS"
	envWskitStateDir          = "WSKIT_STATE_DIR"
	envWskitCodeRoots         = "WSKIT_CODE_ROOTS"
	envWskitWorkspaceRoots    = "WSKIT_WORKSPACE_ROOTS"
	envWskitPersonOwnedClaude = "WSKIT_PERSON_OWNED_CLAUDE_MD"
	envWskitApprovePlan       = "WSKIT_APPROVE_PLAN"

	flagPlanDigest = "plan-digest"

	agentSettingsStateSubdir = "agent-settings"
	agentSettingsBackupsDir  = "backups"
	agentSettingsReceiptFile = "last-receipt.json"
	agentSettingsPlanFile    = "last-plan.json"
	backupMetaFile           = "meta.json"
	ruleAgentSettingsRefused = "agent-settings-policy"
	cliPlanSchemaVersion     = 1
	cliEventSchemaVersion    = 1
	cliDoctorSchemaVersion   = 1
	cliResultSchemaVersion   = 1
	cliStateDirPerm          = fs.FileMode(0o700)
	cliPrivateFilePerm       = fs.FileMode(0o600)
	shortDigestLen           = 12
	fullDigestLen            = 64
	rollbackTimeout          = 30 * time.Second
	defaultFallbackRunID     = "run-agent-settings"
	statusPass               = "PASS"
	statusFail               = "FAIL"
)

type agentSettingsTOML struct {
	ClaudeInstructionsRoute        string   `toml:"claude_instructions_route"`
	ClaudeRemoveParentAgentsImport *bool    `toml:"claude_remove_parent_agents_import"`
	CodeRoots                      []string `toml:"code_roots"`
	WorkspaceRoots                 []string `toml:"workspace_roots"`
	PersonOwnedClaudeMD            []string `toml:"person_owned_claude_md"`
	ClaudeHomes                    []string `toml:"claude_homes"`
	AgentManagerProfileDirs        []string `toml:"agent_manager_profile_dirs"`
}

type agentSettingsConfigFile struct {
	AgentSettings agentSettingsTOML `toml:"agent_settings"`
	Identity      struct {
		MachineHostname string `toml:"machine_hostname"`
	} `toml:"identity"`
	Machine struct {
		Hostname string `toml:"hostname"`
	} `toml:"machine"`
	Accounts struct {
		Agent string `toml:"agent"`
	} `toml:"accounts"`
}

type agentSettingsEnv struct {
	unitOpts   agentsettings.Options
	doctorOpts agentsettings.DoctorOptions
	inputs     contract.Inputs
	stateDir   string
}

func loadAgentSettingsEnv(opts Options, shared *sharedFlags) (agentSettingsEnv, error) {
	homeDir := strings.TrimSpace(opts.Getenv(envHome))
	osName := agentsettings.NormaliseOS(opts.Getenv(envWskitOS))
	if osName == "" {
		osName = agentsettings.NormaliseOS(runtime.GOOS)
	}

	cfgMap := map[contract.ConfigKey]string{}
	disc := agentsettings.DiscoveryOptions{
		OS:      osName,
		HomeDir: homeDir,
	}
	if extraDir := strings.TrimSpace(opts.Getenv(envClaudeConfigDir)); extraDir != "" {
		disc.ExtraClaudeHomes = append(disc.ExtraClaudeHomes, extraDir)
	}
	var personOwned []string
	var machine, account string

	if shared.config != "" {
		raw, err := os.ReadFile(shared.config) //nolint:gosec // user-supplied --config path
		if err != nil {
			return agentSettingsEnv{}, fmt.Errorf("read config %q: %w", shared.config, err)
		}
		var doc agentSettingsConfigFile
		md, err := toml.Decode(string(raw), &doc)
		if err != nil {
			return agentSettingsEnv{}, &Error{Class: ClassUsage, Err: fmt.Errorf("decode config %q: %w", shared.config, err)}
		}
		for _, k := range md.Undecoded() {
			if len(k) > 0 && k[0] == "agent_settings" {
				return agentSettingsEnv{}, &Error{Class: ClassUsage, Err: fmt.Errorf("%w: unknown agent_settings key %q in %q", ErrUsage, k.String(), shared.config)}
			}
		}
		if doc.AgentSettings.ClaudeInstructionsRoute != "" {
			cfgMap[agentsettings.ConfigClaudeInstructionsRoute] = doc.AgentSettings.ClaudeInstructionsRoute
		}
		if doc.AgentSettings.ClaudeRemoveParentAgentsImport != nil {
			if *doc.AgentSettings.ClaudeRemoveParentAgentsImport {
				cfgMap[agentsettings.ConfigClaudeRemoveParentImport] = "true"
			} else {
				cfgMap[agentsettings.ConfigClaudeRemoveParentImport] = "false"
			}
		}
		disc.CodeRoots = append(disc.CodeRoots, doc.AgentSettings.CodeRoots...)
		disc.WorkspaceRoots = append(disc.WorkspaceRoots, doc.AgentSettings.WorkspaceRoots...)
		disc.ExtraClaudeHomes = append(disc.ExtraClaudeHomes, doc.AgentSettings.ClaudeHomes...)
		disc.AgentManagerProfileDirs = append(disc.AgentManagerProfileDirs, doc.AgentSettings.AgentManagerProfileDirs...)
		personOwned = append(personOwned, doc.AgentSettings.PersonOwnedClaudeMD...)

		machine = strings.TrimSpace(doc.Identity.MachineHostname)
		if machine == "" {
			machine = strings.TrimSpace(doc.Machine.Hostname)
		}
		account = strings.TrimSpace(doc.Accounts.Agent)
	}

	if v := strings.TrimSpace(opts.Getenv(envWskitCodeRoots)); v != "" {
		cfgMap[agentsettings.ConfigCodeRoots] = v
		disc.CodeRoots = append(disc.CodeRoots, splitCSVPaths(v)...)
	}
	if v := strings.TrimSpace(opts.Getenv(envWskitWorkspaceRoots)); v != "" {
		cfgMap[agentsettings.ConfigWorkspaceRoots] = v
		disc.WorkspaceRoots = append(disc.WorkspaceRoots, splitCSVPaths(v)...)
	}
	if v := strings.TrimSpace(opts.Getenv(envWskitPersonOwnedClaude)); v != "" {
		cfgMap[agentsettings.ConfigPersonOwnedClaudeMD] = v
		personOwned = append(personOwned, splitCSVPaths(v)...)
	}

	stateDir := strings.TrimSpace(opts.Getenv(envWskitStateDir))
	if stateDir == "" && homeDir != "" {
		if osName == agentsettings.OSMacOS {
			stateDir = filepath.Join(homeDir, "Library", "Application Support", "agent-workstation-kit", "state")
		} else {
			stateDir = filepath.Join(homeDir, ".local", "state", "agent-workstation-kit")
		}
	}

	wantRoute := cfgMap[agentsettings.ConfigClaudeInstructionsRoute]
	unitOpts := agentsettings.Options{
		Discovery:           disc,
		PersonOwnedClaudeMD: personOwned,
		Config:              cfgMap,
		Machine:             machine,
		Account:             account,
	}
	doctorOpts := agentsettings.DoctorOptions{
		Discovery:           disc,
		PersonOwnedClaudeMD: personOwned,
		Machine:             machine,
		Account:             account,
		WantRoute:           wantRoute,
	}
	inputs := contract.Inputs{
		Config: cfgMap,
		Platform: contract.PlatformFacts{
			OS:   osName,
			Arch: runtime.GOARCH,
		},
		FormFactor: contract.FormFactorFixed,
		Topology:   contract.TopologySeparate,
	}
	return agentSettingsEnv{
		unitOpts:   unitOpts,
		doctorOpts: doctorOpts,
		inputs:     inputs,
		stateDir:   stateDir,
	}, nil
}

func splitCSVPaths(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' })
	var out []string
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, filepath.Clean(trimmed))
		}
	}
	return out
}

func mapAgentSettingsError(err error) error {
	if err == nil {
		return nil
	}
	var cliErr *Error
	if errors.As(err, &cliErr) {
		return err
	}
	switch {
	case errors.Is(err, agentsettings.ErrProjectScopeRefused), errors.Is(err, agentsettings.ErrSymlinkTarget):
		return NewRefusal(ruleAgentSettingsRefused, err)
	case errors.Is(err, agentsettings.ErrInvalidConfig):
		return &Error{Class: ClassUsage, Err: err}
	case errors.Is(err, agentsettings.ErrPlanDrift):
		return &Error{Class: ClassDrift, Err: err}
	default:
		return &Error{Class: ClassFailed, Err: err}
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("write json: %w", err)
	}
	return nil
}

// jsonLineEventSink emits contract.Event values as event.schema.json lines on w.
type jsonLineEventSink struct {
	mu  sync.Mutex
	w   io.Writer
	seq uint64
}

type eventWire struct {
	SchemaVersion int                         `json:"schema_version"`
	Seq           uint64                      `json:"seq"`
	Time          time.Time                   `json:"time"`
	RunID         contract.RunID              `json:"run_id"`
	Unit          contract.UnitID             `json:"unit"`
	Step          contract.StepID             `json:"step"`
	Kind          contract.EventKind          `json:"kind"`
	Text          string                      `json:"text"`
	Data          map[contract.DataKey]string `json:"data"`
}

func (s *jsonLineEventSink) Deliver(e contract.Event) {
	if s == nil || s.w == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	runID := e.RunID
	if runID == "" {
		runID = defaultFallbackRunID
	}
	t := e.Time
	if t.IsZero() {
		t = time.Now().UTC()
	}
	unit := e.Unit
	if unit == "" {
		unit = contract.UnitAgentSettings
	}
	step := e.Step
	if step == "" {
		step = contract.StepApply
	}
	text := strings.ReplaceAll(strings.ReplaceAll(e.Text, "\r", " "), "\n", " ")
	_ = writeJSON(s.w, eventWire{
		SchemaVersion: cliEventSchemaVersion,
		Seq:           s.seq,
		Time:          t.UTC(),
		RunID:         runID,
		Unit:          unit,
		Step:          step,
		Kind:          e.Kind,
		Text:          text,
		Data:          e.Data,
	})
}

type planWire struct {
	SchemaVersion int                  `json:"schema_version"`
	ID            contract.PlanID      `json:"id"`
	Unit          contract.UnitID      `json:"unit"`
	Digest        contract.Digest      `json:"digest"`
	Changes       []contract.Change    `json:"changes"`
	NonDefaults   []contract.ConfigKey `json:"non_defaults"`
	BlockedBy     []string             `json:"blocked_by"`
	CannotUndo    []string             `json:"cannot_undo"`
	Outcome       *contract.Outcome    `json:"outcome"`
}

func toPlanWire(p contract.Plan) planWire {
	changes := p.Changes
	if changes == nil {
		changes = []contract.Change{}
	}
	nonDefaults := p.NonDefaults
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}
	blockedBy := p.BlockedBy
	if blockedBy == nil {
		blockedBy = []string{}
	}
	cannotUndo := p.CannotUndo
	if cannotUndo == nil {
		cannotUndo = []string{}
	}
	return planWire{
		SchemaVersion: cliPlanSchemaVersion,
		ID:            p.ID,
		Unit:          p.Unit,
		Digest:        p.Digest,
		Changes:       changes,
		NonDefaults:   nonDefaults,
		BlockedBy:     blockedBy,
		CannotUndo:    cannotUndo,
		Outcome:       p.Outcome,
	}
}

type applyResponse struct {
	SchemaVersion int                        `json:"schema_version"`
	Applied       bool                       `json:"applied"`
	Unit          contract.UnitID            `json:"unit"`
	Plan          planWire                   `json:"plan"`
	Receipt       *contract.Receipt          `json:"receipt,omitempty"`
	Verify        *contract.Result           `json:"verify,omitempty"`
	Handovers     []agentsettings.GuidedStep `json:"handovers"`
	GuidedSteps   []agentsettings.GuidedStep `json:"guided_steps"`
}

type revertResponse struct {
	SchemaVersion int                      `json:"schema_version"`
	Applied       bool                     `json:"applied"`
	Unit          contract.UnitID          `json:"unit"`
	ReceiptRunID  contract.RunID           `json:"receipt_run_id"`
	Changes       []contract.AppliedChange `json:"changes"`
}

type doctorWire struct {
	SchemaVersion int `json:"schema_version"`
	agentsettings.DoctorReport
}

type statusWire struct {
	SchemaVersion int `json:"schema_version"`
	contract.Status
}

// cliBackupStore persists pre-apply backups on disk inside a private 0700
// state directory so `wskit agent-settings revert --apply` restores every
// modified file byte-for-byte in a later process invocation.
type cliBackupStore struct {
	root string
}

type storedBackupMeta struct {
	Perm  fs.FileMode    `json:"perm"`
	Owner contract.Owner `json:"owner"`
}

func newCLIBackupStore(stateDir string) *cliBackupStore {
	return &cliBackupStore{root: filepath.Join(stateDir, agentSettingsStateSubdir, agentSettingsBackupsDir)}
}

func (s *cliBackupStore) entryDir(ref contract.BackupRef) (string, error) {
	clean := filepath.Clean(string(ref))
	if clean == "." || clean == "" || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) || strings.Contains(clean, string(filepath.Separator)+"..") {
		return "", fmt.Errorf("invalid backup ref %q", ref)
	}
	return filepath.Join(s.root, clean), nil
}

func (s *cliBackupStore) Save(ref contract.BackupRef, entry agentsettings.BackupEntry) error {
	dir, err := s.entryDir(ref)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, cliStateDirPerm); err != nil {
		return fmt.Errorf("create backup dir: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(dir, "data"), entry.Data, cliPrivateFilePerm); err != nil {
		return err
	}
	metaRaw, err := json.Marshal(storedBackupMeta{Perm: entry.Perm, Owner: entry.Owner})
	if err != nil {
		return fmt.Errorf("marshal backup meta: %w", err)
	}
	return writeFileAtomic(filepath.Join(dir, backupMetaFile), metaRaw, cliPrivateFilePerm)
}

func (s *cliBackupStore) Load(ref contract.BackupRef) (agentsettings.BackupEntry, bool) {
	dir, err := s.entryDir(ref)
	if err != nil {
		return agentsettings.BackupEntry{}, false
	}
	data, err := os.ReadFile(filepath.Join(dir, "data")) //nolint:gosec // validated ref under private state dir
	if err != nil {
		return agentsettings.BackupEntry{}, false
	}
	entry := agentsettings.BackupEntry{
		Data:  data,
		Perm:  cliPrivateFilePerm,
		Owner: contract.Owner{UID: os.Getuid(), GID: os.Getgid()},
	}
	if metaRaw, err := os.ReadFile(filepath.Join(dir, backupMetaFile)); err == nil { //nolint:gosec // validated ref under private state dir
		var meta storedBackupMeta
		if json.Unmarshal(metaRaw, &meta) == nil {
			if meta.Perm != 0 {
				entry.Perm = meta.Perm
			}
			entry.Owner = meta.Owner
		}
	}
	return entry, true
}

func prepareTempFile(path string, data []byte, perm fs.FileMode) (string, func(), error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".wskit-tmp-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temp for %q: %w", path, err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", nil, fmt.Errorf("write temp for %q: %w", path, err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", nil, fmt.Errorf("chmod temp for %q: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", nil, fmt.Errorf("sync temp for %q: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("close temp for %q: %w", path, err)
	}
	return tmpPath, cleanup, nil
}

func syncParentDir(dir string) {
	if dirFile, err := os.Open(dir); err == nil { //nolint:gosec // parent of already-validated target path
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
}

func writeFileAtomic(path string, data []byte, perm fs.FileMode) error {
	tmpPath, cleanup, err := prepareTempFile(path, data, perm)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return fmt.Errorf("rename temp to %q: %w", path, err)
	}
	syncParentDir(filepath.Dir(path))
	return nil
}

// writeFileNoClobber writes data to a synced temp file in the target directory
// and commits it via a hard link so a concurrently created target fails with
// ErrPlanDrift instead of being overwritten.
func writeFileNoClobber(path string, data []byte, perm fs.FileMode, beforeCommit func() error) error {
	tmpPath, cleanup, err := prepareTempFile(path, data, perm)
	if err != nil {
		return err
	}
	if beforeCommit != nil {
		if err := beforeCommit(); err != nil {
			cleanup()
			return err
		}
	}
	if err := os.Link(tmpPath, path); err != nil {
		cleanup()
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%w: %q was created before commit", agentsettings.ErrPlanDrift, path)
		}
		return fmt.Errorf("link temp to %q: %w", path, err)
	}
	cleanup()
	syncParentDir(filepath.Dir(path))
	return nil
}

// writeFileCheckedReplace prepares and syncs the replacement temp file first,
// then runs checkFinal immediately before os.Rename so any concurrent edit
// during backup or temp-file write is caught before replacing the target.
func writeFileCheckedReplace(path string, data []byte, perm fs.FileMode, checkFinal func() error, beforeCommit func() error) error {
	tmpPath, cleanup, err := prepareTempFile(path, data, perm)
	if err != nil {
		return err
	}
	if beforeCommit != nil {
		if err := beforeCommit(); err != nil {
			cleanup()
			return err
		}
	}
	if checkFinal != nil {
		if err := checkFinal(); err != nil {
			cleanup()
			return err
		}
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return fmt.Errorf("rename temp to %q: %w", path, err)
	}
	syncParentDir(filepath.Dir(path))
	return nil
}

// cliUnitTx executes declared file writes and removals atomically on disk,
// verifying planned Before preconditions at the write boundary and backing up
// pre-existing files into backups before mutating them.
type cliUnitTx struct {
	mu           sync.Mutex
	runID        contract.RunID
	desc         contract.Description
	allowed      map[string]bool
	expected     map[string]contract.Change
	backups      *cliBackupStore
	sink         contract.Sink
	changes      []contract.AppliedChange
	seq          int
	beforeWrite  func(path string) error
	beforeCommit func(path string) error
}

var _ contract.Tx = (*cliUnitTx)(nil)

func newCLIUnitTx(
	runID contract.RunID,
	desc contract.Description,
	expected map[string]contract.Change,
	backups *cliBackupStore,
	sink contract.Sink,
) *cliUnitTx {
	allowed := make(map[string]bool, len(desc.OwnedPaths))
	for _, p := range desc.OwnedPaths {
		allowed[filepath.Clean(p)] = true
	}
	return &cliUnitTx{
		runID:    runID,
		desc:     desc,
		allowed:  allowed,
		expected: expected,
		backups:  backups,
		sink:     sink,
	}
}

func expectedChangesMap(changes []contract.Change) map[string]contract.Change {
	m := make(map[string]contract.Change, len(changes))
	for _, ch := range changes {
		m[filepath.Clean(ch.Target)] = ch
	}
	return m
}

func (t *cliUnitTx) checkExpectedLocked(clean string, exists bool, liveDigest contract.Digest) error {
	if t.expected == nil {
		return nil
	}
	exp, ok := t.expected[clean]
	if !ok {
		return fmt.Errorf("%w: %q is not present in approved plan", agentsettings.ErrPlanDrift, clean)
	}
	if exists {
		if exp.Action == contract.ActionCreate && exp.Before == "" {
			return fmt.Errorf("%w: %q was created after plan preview", agentsettings.ErrPlanDrift, clean)
		}
		if exp.Before != "" && liveDigest != exp.Before {
			return fmt.Errorf("%w: %q changed since plan preview (expected %s, live %s)", agentsettings.ErrPlanDrift, clean, shortDigest(exp.Before), shortDigest(liveDigest))
		}
		return nil
	}
	if exp.Before != "" || exp.Action == contract.ActionReplace {
		return fmt.Errorf("%w: %q disappeared after plan preview (expected %s)", agentsettings.ErrPlanDrift, clean, shortDigest(exp.Before))
	}
	return nil
}

func (t *cliUnitTx) WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write %q: %w", path, err)
	}
	clean := filepath.Clean(path)
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.allowed[clean] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if t.beforeWrite != nil {
		if err := t.beforeWrite(clean); err != nil {
			return err
		}
	}
	var before contract.Digest
	var ref contract.BackupRef
	var prev []byte
	var prevPerm fs.FileMode
	exists := false
	action := contract.ActionCreate
	if info, err := os.Lstat(clean); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %q", agentsettings.ErrSymlinkTarget, clean)
		}
		var readErr error
		prev, readErr = os.ReadFile(clean) //nolint:gosec // declared unit path checked against OwnedPaths and symlink-checked
		if readErr != nil {
			return fmt.Errorf("read existing %q for backup: %w", clean, readErr)
		}
		exists = true
		action = contract.ActionReplace
		before = digestCLIBytes(prev)
		prevPerm = info.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("lstat %q: %w", clean, err)
	}
	if err := t.checkExpectedLocked(clean, exists, before); err != nil {
		return err
	}
	if exists && t.backups != nil {
		t.seq++
		ref = contract.BackupRef(filepath.Join(string(t.runID), fmt.Sprintf("entry-%04d", t.seq)))
		if err := t.backups.Save(ref, agentsettings.BackupEntry{
			Data:  prev,
			Perm:  prevPerm,
			Owner: owner,
		}); err != nil {
			return err
		}
	}
	var beforeCommit func() error
	if t.beforeCommit != nil {
		beforeCommit = func() error { return t.beforeCommit(clean) }
	}
	var writeErr error
	switch {
	case t.expected == nil:
		writeErr = writeFileAtomic(clean, data, perm)
	case !exists:
		writeErr = writeFileNoClobber(clean, data, perm, beforeCommit)
	default:
		checkFinal := func() error {
			info, err := os.Lstat(clean)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return t.checkExpectedLocked(clean, false, "")
				}
				return fmt.Errorf("lstat %q before commit: %w", clean, err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: %q", agentsettings.ErrSymlinkTarget, clean)
			}
			live, err := os.ReadFile(clean) //nolint:gosec // declared unit path checked against OwnedPaths and symlink-checked
			if err != nil {
				return fmt.Errorf("read %q before commit: %w", clean, err)
			}
			return t.checkExpectedLocked(clean, true, digestCLIBytes(live))
		}
		writeErr = writeFileCheckedReplace(clean, data, perm, checkFinal, beforeCommit)
	}
	if writeErr != nil {
		return writeErr
	}
	after := digestCLIBytes(data)
	t.changes = append(t.changes, contract.AppliedChange{
		Change: contract.Change{
			Target: clean,
			Action: action,
			Before: before,
			After:  after,
			Risk:   contract.RiskLow,
		},
		Backup: ref,
	})
	t.emitLocked(contract.Event{
		RunID: t.runID,
		Unit:  t.desc.Unit,
		Step:  contract.StepApply,
		Kind:  contract.EventChange,
		Text:  fmt.Sprintf("%s %s", action, clean),
		Data: map[contract.DataKey]string{
			contract.DataPath:   clean,
			contract.DataAction: string(action),
			contract.DataDigest: string(after),
		},
	})
	return nil
}

func (t *cliUnitTx) Remove(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("remove %q: %w", path, err)
	}
	clean := filepath.Clean(path)
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.allowed[clean] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if t.beforeWrite != nil {
		if err := t.beforeWrite(clean); err != nil {
			return err
		}
	}
	if info, err := os.Lstat(clean); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %q", agentsettings.ErrSymlinkTarget, clean)
		}
		if t.expected != nil {
			live, readErr := os.ReadFile(clean) //nolint:gosec // declared unit path checked against OwnedPaths and symlink-checked
			if readErr != nil {
				return fmt.Errorf("read %q before remove: %w", clean, readErr)
			}
			if err := t.checkExpectedLocked(clean, true, digestCLIBytes(live)); err != nil {
				return err
			}
		}
		if err := os.Remove(clean); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %q: %w", clean, err)
		}
		syncParentDir(filepath.Dir(clean))
	} else if errors.Is(err, fs.ErrNotExist) {
		if err := t.checkExpectedLocked(clean, false, ""); err != nil {
			return err
		}
	} else {
		return fmt.Errorf("lstat %q: %w", clean, err)
	}
	t.changes = append(t.changes, contract.AppliedChange{
		Change: contract.Change{Target: clean, Action: contract.ActionRemove, Risk: contract.RiskLow},
	})
	return nil
}

func (t *cliUnitTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return ErrNotImplemented
}

func (t *cliUnitTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error {
	return ErrNotImplemented
}

func (t *cliUnitTx) RemoveBlock(context.Context, string, contract.BlockID) error {
	return ErrNotImplemented
}

func (t *cliUnitTx) Package(context.Context, contract.PackageState) error {
	return ErrNotImplemented
}

func (t *cliUnitTx) Service(context.Context, contract.ServiceState) error {
	return ErrNotImplemented
}

func (t *cliUnitTx) UserGroup(context.Context, contract.UserGroupState) error {
	return ErrNotImplemented
}

func (t *cliUnitTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{}, ErrNotImplemented
}

func (t *cliUnitTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return ErrNotImplemented
}

func (t *cliUnitTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, ErrNotImplemented
}

func (t *cliUnitTx) Emit(e contract.Event) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.emitLocked(e)
}

func (t *cliUnitTx) emitLocked(e contract.Event) {
	if t.sink == nil {
		return
	}
	if e.RunID == "" {
		e.RunID = t.runID
	}
	if e.Unit == "" {
		e.Unit = t.desc.Unit
	}
	t.sink.Deliver(e)
}

func (t *cliUnitTx) receipt(planDigest contract.Digest, outcome contract.Outcome) contract.Receipt {
	t.mu.Lock()
	defer t.mu.Unlock()
	return contract.Receipt{
		RunID:      t.runID,
		Unit:       t.desc.Unit,
		PlanDigest: planDigest,
		Changes:    slices.Clone(t.changes),
		Time:       time.Now().UTC(),
		Outcome:    outcome,
	}
}

func digestCLIBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func newCLIRunID() (contract.RunID, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate run ID: %w", err)
	}
	return contract.RunID("run-" + hex.EncodeToString(b[:])), nil
}

func receiptPathFor(stateDir string) string {
	return filepath.Join(stateDir, agentSettingsStateSubdir, agentSettingsReceiptFile)
}

func planPathFor(stateDir string) string {
	return filepath.Join(stateDir, agentSettingsStateSubdir, agentSettingsPlanFile)
}

func saveLastReceipt(stateDir string, r contract.Receipt) error {
	p := receiptPathFor(stateDir)
	if err := os.MkdirAll(filepath.Dir(p), cliStateDirPerm); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal receipt: %w", err)
	}
	raw = append(raw, '\n')
	return writeFileAtomic(p, raw, cliPrivateFilePerm)
}

func loadLastReceipt(stateDir string) (contract.Receipt, bool, error) {
	if stateDir == "" {
		return contract.Receipt{}, false, nil
	}
	p := receiptPathFor(stateDir)
	raw, err := os.ReadFile(p) //nolint:gosec // private state directory path
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return contract.Receipt{}, false, nil
		}
		return contract.Receipt{}, false, fmt.Errorf("read receipt %q: %w", p, err)
	}
	var r contract.Receipt
	if err := json.Unmarshal(raw, &r); err != nil {
		return contract.Receipt{}, false, fmt.Errorf("decode receipt %q: %w", p, err)
	}
	return r, true, nil
}

func saveLastPlan(stateDir string, plan contract.Plan) error {
	if stateDir == "" {
		return nil
	}
	p := planPathFor(stateDir)
	if err := os.MkdirAll(filepath.Dir(p), cliStateDirPerm); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	raw, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal staged plan: %w", err)
	}
	raw = append(raw, '\n')
	return writeFileAtomic(p, raw, cliPrivateFilePerm)
}

func loadLastPlan(stateDir string) (contract.Plan, bool, error) {
	if stateDir == "" {
		return contract.Plan{}, false, nil
	}
	p := planPathFor(stateDir)
	raw, err := os.ReadFile(p) //nolint:gosec // private state directory path
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return contract.Plan{}, false, nil
		}
		return contract.Plan{}, false, fmt.Errorf("read staged plan %q: %w", p, err)
	}
	var plan contract.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return contract.Plan{}, false, fmt.Errorf("decode staged plan %q: %w", p, err)
	}
	return plan, true, nil
}

func clearLastPlan(stateDir string) {
	if stateDir == "" {
		return
	}
	_ = os.Remove(planPathFor(stateDir))
}

func shortDigest(d contract.Digest) string {
	s := string(d)
	if len(s) <= shortDigestLen {
		return s
	}
	return s[:shortDigestLen]
}

func validateApprovalDigest(raw string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if len(norm) < shortDigestLen || len(norm) > fullDigestLen {
		return "", &Error{
			Class: ClassUsage,
			Err:   fmt.Errorf("%w: plan approval digest must be %d to %d hexadecimal characters", ErrUsage, shortDigestLen, fullDigestLen),
		}
	}
	for i := range len(norm) {
		c := norm[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", &Error{
				Class: ClassUsage,
				Err:   fmt.Errorf("%w: plan approval digest must contain only hexadecimal characters", ErrUsage),
			}
		}
	}
	return norm, nil
}

func readApprovalDigest(cmd *cobra.Command, opts Options) (string, error) {
	var approveFlag, digestFlag string
	if f := cmd.Flags().Lookup(flagApprovePlan); f != nil {
		approveFlag = strings.TrimSpace(f.Value.String())
	}
	if f := cmd.Flags().Lookup(flagPlanDigest); f != nil {
		digestFlag = strings.TrimSpace(f.Value.String())
	}
	if approveFlag != "" && digestFlag != "" && !strings.EqualFold(approveFlag, digestFlag) {
		return "", &Error{
			Class: ClassUsage,
			Err:   fmt.Errorf("%w: --%s and --%s disagree", ErrUsage, flagApprovePlan, flagPlanDigest),
		}
	}
	raw := approveFlag
	if raw == "" {
		raw = digestFlag
	}
	if raw == "" {
		raw = strings.TrimSpace(opts.Getenv(envWskitApprovePlan))
	}
	if raw == "" {
		return "", nil
	}
	return validateApprovalDigest(raw)
}

func matchesPlanDigest(planDigest contract.Digest, approval string) bool {
	if approval == "" || planDigest == "" {
		return false
	}
	return strings.HasPrefix(strings.ToLower(string(planDigest)), approval)
}

// resolveApprovedPlan binds CLI --apply to the previewed plan digest so edits
// made after preview fail closed with ErrPlanDrift instead of silently being
// absorbed into a freshly computed plan.
func resolveApprovedPlan(stateDir string, freshPlan contract.Plan, approval string) (contract.Plan, error) {
	stagedPlan, hasStaged, err := loadLastPlan(stateDir)
	if err != nil {
		return contract.Plan{}, err
	}
	if approval != "" {
		if hasStaged && matchesPlanDigest(stagedPlan.Digest, approval) {
			if stagedPlan.Digest != freshPlan.Digest {
				return contract.Plan{}, fmt.Errorf(
					"%w: files or inputs changed since previewed plan %s (current digest %s); re-run preview before applying",
					agentsettings.ErrPlanDrift,
					shortDigest(stagedPlan.Digest),
					shortDigest(freshPlan.Digest),
				)
			}
			return stagedPlan, nil
		}
		if matchesPlanDigest(freshPlan.Digest, approval) {
			return freshPlan, nil
		}
		return contract.Plan{}, fmt.Errorf(
			"%w: approval digest %s does not match current plan %s; re-run preview before applying",
			agentsettings.ErrPlanDrift,
			approval,
			shortDigest(freshPlan.Digest),
		)
	}
	if hasStaged {
		if stagedPlan.Digest != freshPlan.Digest {
			return contract.Plan{}, fmt.Errorf(
				"%w: files or inputs changed since last preview %s (current digest %s); re-run preview before applying",
				agentsettings.ErrPlanDrift,
				shortDigest(stagedPlan.Digest),
				shortDigest(freshPlan.Digest),
			)
		}
		return stagedPlan, nil
	}
	return freshPlan, nil
}

// rollbackExpectedChangesMap builds the write-boundary preconditions for
// rollback: each target on disk must still match the After digest that this
// apply wrote (and must not be a symlink) before rollback restores a backup
// or deletes a created file.
func rollbackExpectedChangesMap(changes []contract.AppliedChange) map[string]contract.Change {
	m := make(map[string]contract.Change, len(changes))
	for _, ch := range changes {
		clean := filepath.Clean(ch.Target)
		action := contract.ActionReplace
		if ch.Action == contract.ActionCreate && ch.Before == "" {
			action = contract.ActionRemove
		}
		m[clean] = contract.Change{
			Target: clean,
			Action: action,
			Before: ch.After,
		}
	}
	return m
}

// rollbackPartialApply undoes any completed file writes from tx in reverse
// order using an uncancelled bounded context, checking each live file against
// its applied After digest (and symlink check) before restoring or deleting it.
// Any drifted file is preserved untouched and surfaced as ClassRecovery (exit 4).
func rollbackPartialApply(
	ctx context.Context,
	u *agentsettings.Unit,
	runID contract.RunID,
	desc contract.Description,
	tx *cliUnitTx,
	planDigest contract.Digest,
	sink contract.Sink,
) error {
	partial := tx.receipt(planDigest, contract.OutcomeFailed)
	if len(partial.Changes) == 0 {
		return nil
	}
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()

	if sink != nil {
		sink.Deliver(contract.Event{
			RunID: runID,
			Unit:  desc.Unit,
			Step:  contract.StepRevert,
			Kind:  contract.EventWarning,
			Text:  fmt.Sprintf("rolling back %d partial change(s) after apply failure", len(partial.Changes)),
		})
	}
	var errs []error
	for _, ch := range slices.Backward(partial.Changes) {
		if ch.After == "" {
			errs = append(errs, fmt.Errorf("%w: missing applied digest for %q; refusing unsafe rollback", agentsettings.ErrPlanDrift, ch.Target))
			continue
		}
		single := contract.Receipt{
			RunID:      partial.RunID,
			Unit:       partial.Unit,
			PlanDigest: partial.PlanDigest,
			Changes:    []contract.AppliedChange{ch},
			Time:       partial.Time,
			Outcome:    contract.OutcomeFailed,
		}
		rbTx := newCLIUnitTx(runID, desc, rollbackExpectedChangesMap(single.Changes), nil, sink)
		if err := u.Revert(rbCtx, rbTx, single); err != nil {
			errs = append(errs, fmt.Errorf("preserve %q (rollback refused): %w", ch.Target, err))
			continue
		}
		if err := verifyRolledBackChanges(single.Changes); err != nil {
			errs = append(errs, fmt.Errorf("verify rollback of %q: %w", ch.Target, err))
		}
	}
	if len(errs) > 0 {
		return &Error{
			Class: ClassRecovery,
			Err:   fmt.Errorf("rollback incomplete after partial apply: %w", errors.Join(errs...)),
		}
	}
	return nil
}

func verifyRolledBackChanges(changes []contract.AppliedChange) error {
	for _, ch := range slices.Backward(changes) {
		clean := filepath.Clean(ch.Target)
		if ch.Action == contract.ActionCreate && ch.Before == "" {
			if _, err := os.Lstat(clean); err == nil {
				return fmt.Errorf("created file %q still present after rollback", clean)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("verify removed %q after rollback: %w", clean, err)
			}
			continue
		}
		got, err := os.ReadFile(clean) //nolint:gosec // declared unit target verified during rollback
		if err != nil {
			return fmt.Errorf("verify restored %q after rollback: %w", clean, err)
		}
		if ch.Before != "" && digestCLIBytes(got) != ch.Before {
			return fmt.Errorf("restored %q digest mismatch after rollback", clean)
		}
	}
	return nil
}

func runAgentSettingsPlan(cmd *cobra.Command, opts Options, shared *sharedFlags) error {
	env, err := loadAgentSettingsEnv(opts, shared)
	if err != nil {
		return mapAgentSettingsError(err)
	}
	if shared.json {
		env.unitOpts.Sink = &jsonLineEventSink{w: cmd.ErrOrStderr()}
	}
	u := agentsettings.New(env.unitOpts)
	plan, err := u.Plan(cmd.Context(), env.inputs)
	if err != nil {
		return mapAgentSettingsError(err)
	}
	if err := saveLastPlan(env.stateDir, plan); err != nil {
		return mapAgentSettingsError(err)
	}
	report, _ := u.LastPlanReport()
	if shared.json {
		return writeJSON(cmd.OutOrStdout(), toPlanWire(plan))
	}
	return writePlainPlanReport(cmd.OutOrStdout(), report, false)
}

func runAgentSettingsApply(cmd *cobra.Command, opts Options, shared *sharedFlags) error {
	env, err := loadAgentSettingsEnv(opts, shared)
	if err != nil {
		return mapAgentSettingsError(err)
	}
	approval, err := readApprovalDigest(cmd, opts)
	if err != nil {
		return err
	}
	var sink contract.Sink
	if shared.json {
		sink = &jsonLineEventSink{w: cmd.ErrOrStderr()}
		env.unitOpts.Sink = sink
	}
	var backups *cliBackupStore
	if env.stateDir != "" {
		backups = newCLIBackupStore(env.stateDir)
		env.unitOpts.Backups = backups
	}
	u := agentsettings.New(env.unitOpts)

	freshPlan, err := u.Plan(cmd.Context(), env.inputs)
	if err != nil {
		return mapAgentSettingsError(err)
	}
	report, _ := u.LastPlanReport()

	if !shared.apply {
		if err := saveLastPlan(env.stateDir, freshPlan); err != nil {
			return mapAgentSettingsError(err)
		}
		if shared.json {
			return writeJSON(cmd.OutOrStdout(), applyResponse{
				SchemaVersion: cliResultSchemaVersion,
				Applied:       false,
				Unit:          u.ID(),
				Plan:          toPlanWire(freshPlan),
				Handovers:     report.Handovers,
				GuidedSteps:   report.GuidedSteps,
			})
		}
		return writePlainPlanReport(cmd.OutOrStdout(), report, true)
	}

	if env.stateDir == "" {
		return &Error{Class: ClassFailed, Err: errors.New("cannot apply without a state directory (set HOME or WSKIT_STATE_DIR)")}
	}
	plan, err := resolveApprovedPlan(env.stateDir, freshPlan, approval)
	if err != nil {
		return mapAgentSettingsError(err)
	}
	desc, err := u.Describe(cmd.Context())
	if err != nil {
		return mapAgentSettingsError(err)
	}
	runID, err := newCLIRunID()
	if err != nil {
		return mapAgentSettingsError(err)
	}
	receipt, res, err := applyAndCommitAgentSettings(
		cmd.Context(), u, runID, desc, plan, backups, sink, env.stateDir, saveLastReceipt,
	)
	if err != nil {
		return err
	}
	clearLastPlan(env.stateDir)

	if shared.json {
		return writeJSON(cmd.OutOrStdout(), applyResponse{
			SchemaVersion: cliResultSchemaVersion,
			Applied:       true,
			Unit:          u.ID(),
			Plan:          toPlanWire(plan),
			Receipt:       &receipt,
			Verify:        &res,
			Handovers:     report.Handovers,
			GuidedSteps:   report.GuidedSteps,
		})
	}
	return writePlainApplyReport(cmd.OutOrStdout(), receipt, res, report)
}

func applyAndCommitAgentSettings(
	ctx context.Context,
	u *agentsettings.Unit,
	runID contract.RunID,
	desc contract.Description,
	plan contract.Plan,
	backups *cliBackupStore,
	sink contract.Sink,
	stateDir string,
	saveReceipt func(string, contract.Receipt) error,
) (contract.Receipt, contract.Result, error) {
	tx := newCLIUnitTx(runID, desc, expectedChangesMap(plan.Changes), backups, sink)
	failAndRollback := func(cause error) (contract.Receipt, contract.Result, error) {
		if rbErr := rollbackPartialApply(ctx, u, runID, desc, tx, plan.Digest, sink); rbErr != nil {
			return contract.Receipt{}, contract.Result{}, &Error{Class: ClassRecovery, Err: errors.Join(cause, rbErr)}
		}
		return contract.Receipt{}, contract.Result{}, mapAgentSettingsError(cause)
	}
	if err := u.Apply(ctx, tx, plan); err != nil {
		return failAndRollback(err)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil {
		return failAndRollback(err)
	}
	if res.Outcome != contract.OutcomeVerified {
		return failAndRollback(fmt.Errorf("agent-settings verification failed (%s)", res.Outcome))
	}
	receipt := tx.receipt(plan.Digest, res.Outcome)
	if len(receipt.Changes) > 0 {
		if err := saveReceipt(stateDir, receipt); err != nil {
			return failAndRollback(err)
		}
	}
	return receipt, res, nil
}

func runAgentSettingsVerify(cmd *cobra.Command, opts Options, shared *sharedFlags) error {
	env, err := loadAgentSettingsEnv(opts, shared)
	if err != nil {
		return mapAgentSettingsError(err)
	}
	u := agentsettings.New(env.unitOpts)
	if _, err := u.Plan(cmd.Context(), env.inputs); err != nil {
		return mapAgentSettingsError(err)
	}
	res, err := u.Verify(cmd.Context(), contract.Plan{Unit: u.ID()})
	if err != nil {
		return mapAgentSettingsError(err)
	}
	if shared.json {
		if err := writeJSON(cmd.OutOrStdout(), res); err != nil {
			return err
		}
	} else {
		lines := []string{
			fmt.Sprintf("unit: %s", res.Unit),
			fmt.Sprintf("outcome: %s", res.Outcome),
		}
		for _, ch := range res.Checks {
			status := statusPass
			if !ch.OK {
				status = statusFail
			}
			lines = append(lines, fmt.Sprintf("  %s %s: %s", status, ch.Name, ch.Detail))
		}
		if _, err := io.WriteString(cmd.OutOrStdout(), strings.Join(lines, "\n")+"\n"); err != nil {
			return fmt.Errorf("write verify output: %w", err)
		}
	}
	if res.Outcome != contract.OutcomeVerified {
		return &Error{Class: ClassFailed, Err: fmt.Errorf("agent-settings verify reported %s", res.Outcome), reported: shared.json}
	}
	return nil
}

func runAgentSettingsRevert(cmd *cobra.Command, opts Options, shared *sharedFlags) error {
	env, err := loadAgentSettingsEnv(opts, shared)
	if err != nil {
		return mapAgentSettingsError(err)
	}
	receipt, found, err := loadLastReceipt(env.stateDir)
	if err != nil {
		return mapAgentSettingsError(err)
	}
	if !found {
		return &Error{Class: ClassFailed, Err: errors.New("no recorded agent-settings receipt to revert")}
	}
	if !shared.apply {
		if shared.json {
			return writeJSON(cmd.OutOrStdout(), revertResponse{
				SchemaVersion: cliResultSchemaVersion,
				Applied:       false,
				Unit:          contract.UnitAgentSettings,
				ReceiptRunID:  receipt.RunID,
				Changes:       receipt.Changes,
			})
		}
		lines := []string{
			fmt.Sprintf("Revert preview for run %s (%d change(s)):", receipt.RunID, len(receipt.Changes)),
		}
		for _, ch := range slices.Backward(receipt.Changes) {
			if ch.Action == contract.ActionCreate && ch.Before == "" {
				lines = append(lines, "  remove "+ch.Target)
			} else {
				lines = append(lines, fmt.Sprintf("  restore %s from backup %s", ch.Target, ch.Backup))
			}
		}
		lines = append(lines, "Preview only: no files were modified. Pass --apply to revert these changes.")
		if _, err := io.WriteString(cmd.OutOrStdout(), strings.Join(lines, "\n")+"\n"); err != nil {
			return fmt.Errorf("write revert preview: %w", err)
		}
		return nil
	}

	var sink contract.Sink
	if shared.json {
		sink = &jsonLineEventSink{w: cmd.ErrOrStderr()}
	}
	backups := newCLIBackupStore(env.stateDir)
	env.unitOpts.Backups = backups
	u := agentsettings.New(env.unitOpts)

	owned := make([]string, 0, len(receipt.Changes))
	for _, ch := range receipt.Changes {
		owned = append(owned, filepath.Clean(ch.Target))
	}
	desc := contract.Description{
		Unit:       contract.UnitAgentSettings,
		Scope:      contract.ScopeUser,
		OwnedPaths: owned,
	}
	runID, err := newCLIRunID()
	if err != nil {
		return mapAgentSettingsError(err)
	}
	tx := newCLIUnitTx(runID, desc, nil, nil, sink)
	if err := u.Revert(cmd.Context(), tx, receipt); err != nil {
		return mapAgentSettingsError(err)
	}
	_ = os.Remove(receiptPathFor(env.stateDir))
	clearLastPlan(env.stateDir)

	if shared.json {
		return writeJSON(cmd.OutOrStdout(), revertResponse{
			SchemaVersion: cliResultSchemaVersion,
			Applied:       true,
			Unit:          contract.UnitAgentSettings,
			ReceiptRunID:  receipt.RunID,
			Changes:       receipt.Changes,
		})
	}
	lines := []string{
		fmt.Sprintf("Reverted agent-settings run %s (%d change(s)).", receipt.RunID, len(receipt.Changes)),
	}
	for _, ch := range slices.Backward(receipt.Changes) {
		if ch.Action == contract.ActionCreate && ch.Before == "" {
			lines = append(lines, "  removed "+ch.Target)
		} else {
			lines = append(lines, "  restored "+ch.Target)
		}
	}
	if _, err := io.WriteString(cmd.OutOrStdout(), strings.Join(lines, "\n")+"\n"); err != nil {
		return fmt.Errorf("write revert output: %w", err)
	}
	return nil
}

func runAgentSettingsStatus(cmd *cobra.Command, opts Options, shared *sharedFlags) error {
	env, err := loadAgentSettingsEnv(opts, shared)
	if err != nil {
		return mapAgentSettingsError(err)
	}
	u := agentsettings.New(env.unitOpts)
	st, err := u.Status(cmd.Context())
	if err != nil {
		return mapAgentSettingsError(err)
	}
	if receipt, found, rerr := loadLastReceipt(env.stateDir); rerr == nil && found {
		st.LastReceipt = &receipt
	}
	if shared.json {
		return writeJSON(cmd.OutOrStdout(), statusWire{SchemaVersion: cliResultSchemaVersion, Status: st})
	}
	lines := []string{
		fmt.Sprintf("unit: %s", st.Unit),
		fmt.Sprintf("applied: %t", st.Applied),
	}
	for _, d := range st.Drift {
		lines = append(lines, "  drift: "+d)
	}
	if _, err := io.WriteString(cmd.OutOrStdout(), strings.Join(lines, "\n")+"\n"); err != nil {
		return fmt.Errorf("write status output: %w", err)
	}
	return nil
}

func runAgentSettingsExplain(cmd *cobra.Command, shared *sharedFlags, args []string) error {
	key := agentsettings.ConfigClaudeInstructionsRoute
	if len(args) == 1 && args[0] != contract.UnitAgentSettings.String() {
		key = contract.ConfigKey(args[0])
	}
	exp, err := agentsettings.ExplainSetting(key)
	if err != nil {
		return mapAgentSettingsError(err)
	}
	if shared.json {
		return writeJSON(cmd.OutOrStdout(), exp)
	}
	lines := []string{
		"subject: " + exp.Subject,
		"what: " + exp.What,
		"why: " + exp.Why,
		"default: " + string(exp.Default),
		"risk: " + exp.Risk,
		"undo: " + exp.Undo,
		"manual: " + exp.ManualEquivalent,
	}
	if len(exp.Sources) > 0 {
		lines = append(lines, "sources:")
		for _, s := range exp.Sources {
			lines = append(lines, fmt.Sprintf("  - %s (%s; verified %s)", s.URL, s.Purpose, s.LastVerified))
		}
	}
	if _, err := io.WriteString(cmd.OutOrStdout(), strings.Join(lines, "\n")+"\n"); err != nil {
		return fmt.Errorf("write explain output: %w", err)
	}
	return nil
}

func runDoctor(cmd *cobra.Command, opts Options, shared *sharedFlags) error {
	env, err := loadAgentSettingsEnv(opts, shared)
	if err != nil {
		return mapAgentSettingsError(err)
	}
	rep, err := agentsettings.CheckDoctor(cmd.Context(), env.doctorOpts)
	if err != nil {
		return mapAgentSettingsError(err)
	}
	if shared.json {
		if err := writeJSON(cmd.OutOrStdout(), doctorWire{SchemaVersion: cliDoctorSchemaVersion, DoctorReport: rep}); err != nil {
			return err
		}
	} else {
		lines := []string{
			fmt.Sprintf("Doctor (%s): %d home(s) checked, %d parent CLAUDE.md checked, %d finding(s)",
				rep.Unit, len(rep.HomesChecked), len(rep.ParentClaudeMDsChecked), len(rep.Findings)),
		}
		for _, ch := range rep.Checks {
			status := statusPass
			if !ch.OK {
				status = statusFail
			}
			lines = append(lines, fmt.Sprintf("  %s %s: %s", status, ch.Name, ch.Detail))
		}
		for _, f := range rep.Findings {
			lines = append(lines,
				fmt.Sprintf("  [%s] %s (%s): %s", strings.ToUpper(string(f.Severity)), f.Code, f.Path, f.Message),
				"    fix: "+f.Fix,
			)
			if f.GuidedStep != nil {
				lines = append(lines, "", strings.TrimRight(agentsettings.FormatHandoverText(*f.GuidedStep), "\n"))
			}
		}
		if _, err := io.WriteString(cmd.OutOrStdout(), strings.Join(lines, "\n")+"\n"); err != nil {
			return fmt.Errorf("write doctor output: %w", err)
		}
	}
	if !rep.OK() {
		return &Error{Class: ClassDrift, Err: fmt.Errorf("doctor reported %d finding(s)", len(rep.Findings)), reported: shared.json}
	}
	return nil
}

func writePlainPlanReport(w io.Writer, report agentsettings.PlanReport, previewBanner bool) error {
	lines := []string{
		fmt.Sprintf("Plan %s (unit: %s, digest: %s)", report.Plan.ID, report.Plan.Unit, report.Plan.Digest),
	}
	if len(report.Settings) > 0 {
		lines = append(lines, "Settings:")
		for _, s := range report.Settings {
			origin := "override"
			if s.IsDefault {
				origin = "default"
			}
			lines = append(lines, fmt.Sprintf("  - %s = %s (%s): %s", s.Key, s.Value, origin, s.Reason))
		}
	}
	if len(report.Plan.BlockedBy) > 0 {
		lines = append(lines, "Blocked by:")
		for _, blk := range report.Plan.BlockedBy {
			lines = append(lines, "  - "+blk)
		}
	}
	lines = append(lines, fmt.Sprintf("Changes (%d):", len(report.Plan.Changes)))
	for _, ch := range report.Plan.Changes {
		lines = append(lines, fmt.Sprintf("  - %s %s (risk: %s)", ch.Action, ch.Target, ch.Risk))
	}
	if len(report.ClaudeMDEdits) > 0 {
		lines = append(lines, "Parent CLAUDE.md removal previews:")
		for _, ed := range report.ClaudeMDEdits {
			lines = append(lines, strings.TrimRight(ed.DiffPreview, "\n"))
		}
	}
	for _, ho := range report.Handovers {
		lines = append(lines, "", strings.TrimRight(agentsettings.FormatHandoverText(ho), "\n"))
	}
	for _, gs := range report.GuidedSteps {
		lines = append(lines, "", strings.TrimRight(agentsettings.FormatHandoverText(gs), "\n"))
	}
	if previewBanner {
		banner := "Preview only: no files were modified. Pass --apply"
		if short := shortDigest(report.Plan.Digest); short != "" {
			banner += " --approve-plan " + short
		}
		banner += " to apply these changes."
		lines = append(lines, "", banner)
	}
	if _, err := io.WriteString(w, strings.Join(lines, "\n")+"\n"); err != nil {
		return fmt.Errorf("write plan report: %w", err)
	}
	return nil
}

func writePlainApplyReport(w io.Writer, receipt contract.Receipt, res contract.Result, report agentsettings.PlanReport) error {
	lines := []string{
		fmt.Sprintf("Applied %s (run: %s, outcome: %s, changes: %d)", receipt.Unit, receipt.RunID, res.Outcome, len(receipt.Changes)),
	}
	for _, ch := range receipt.Changes {
		lines = append(lines, fmt.Sprintf("  - %s %s", ch.Action, ch.Target))
	}
	for _, chk := range res.Checks {
		status := statusPass
		if !chk.OK {
			status = statusFail
		}
		lines = append(lines, fmt.Sprintf("  %s %s: %s", status, chk.Name, chk.Detail))
	}
	for _, ho := range report.Handovers {
		lines = append(lines, "", strings.TrimRight(agentsettings.FormatHandoverText(ho), "\n"))
	}
	for _, gs := range report.GuidedSteps {
		lines = append(lines, "", strings.TrimRight(agentsettings.FormatHandoverText(gs), "\n"))
	}
	if _, err := io.WriteString(w, strings.Join(lines, "\n")+"\n"); err != nil {
		return fmt.Errorf("write apply report: %w", err)
	}
	return nil
}

func onlyAgentSettingsSelected(units []contract.UnitID) bool {
	if len(units) == 0 {
		return false
	}
	for _, u := range units {
		if u != contract.UnitAgentSettings {
			return false
		}
	}
	return true
}

func newAgentSettingsUnitVerbs(opts Options, shared *sharedFlags) []*cobra.Command {
	name := contract.UnitAgentSettings.String()
	applyCmd := &cobra.Command{
		Use:   contract.VerbApply.String(),
		Short: fmt.Sprintf("%s the %s unit", contract.VerbApply, name),
		Args:  cobra.NoArgs,
		RunE:  runE(func(cmd *cobra.Command, _ []string) error { return runAgentSettingsApply(cmd, opts, shared) }),
	}
	applyCmd.Flags().String(flagPlanDigest, "", "alias for --approve-plan")
	return []*cobra.Command{
		{
			Use:   contract.VerbPlan.String(),
			Short: fmt.Sprintf("%s the %s unit", contract.VerbPlan, name),
			Args:  cobra.NoArgs,
			RunE:  runE(func(cmd *cobra.Command, _ []string) error { return runAgentSettingsPlan(cmd, opts, shared) }),
		},
		applyCmd,
		{
			Use:   contract.VerbVerify.String(),
			Short: fmt.Sprintf("%s the %s unit", contract.VerbVerify, name),
			Args:  cobra.NoArgs,
			RunE:  runE(func(cmd *cobra.Command, _ []string) error { return runAgentSettingsVerify(cmd, opts, shared) }),
		},
		{
			Use:   contract.VerbRevert.String(),
			Short: fmt.Sprintf("%s the %s unit", contract.VerbRevert, name),
			Args:  cobra.NoArgs,
			RunE:  runE(func(cmd *cobra.Command, _ []string) error { return runAgentSettingsRevert(cmd, opts, shared) }),
		},
		{
			Use:   contract.VerbStatus.String(),
			Short: fmt.Sprintf("%s the %s unit", contract.VerbStatus, name),
			Args:  cobra.NoArgs,
			RunE:  runE(func(cmd *cobra.Command, _ []string) error { return runAgentSettingsStatus(cmd, opts, shared) }),
		},
		{
			Use:   contract.VerbExplain.String(),
			Short: fmt.Sprintf("%s the %s unit", contract.VerbExplain, name),
			Args:  cobra.MaximumNArgs(1),
			RunE:  runE(func(cmd *cobra.Command, args []string) error { return runAgentSettingsExplain(cmd, shared, args) }),
		},
	}
}
