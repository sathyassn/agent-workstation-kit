package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	// RecordFilename is the file, in the state folder of the kit, with the root
	// and the folders of the last apply. A command without --config reads them
	// there.
	RecordFilename = "workspace.toml"
	// DefaultRootName is the root, below the home folder, that nobody chose.
	DefaultRootName = "workspace"
	// CheckLastApply is a check that only VerifyLast makes.
	CheckLastApply contract.CheckName = "workspace-last-apply"

	folderPlanPrefix    = "workspace-folders-"
	folderPlanDigestLen = 16
)

var (
	// ErrJournalUndo says that the journal takes the folders back, not the unit.
	ErrJournalUndo = errors.New("workspace: `wskit workspace revert` takes the folders back from the journal")
	// ErrRecordChanged says that the record does not show the folders of the last
	// apply.
	ErrRecordChanged = errors.New("workspace: the folders cannot be confirmed")
)

// FolderOptions say which account the unit serves.
type FolderOptions struct {
	// Home is the home folder, and StateDir the state folder of the kit.
	Home, StateDir string
}

// FolderUnit makes the project folders of one account. It is the part of the
// workspace unit that the commands offer. It clones no repository yet; Unit does,
// and its undo works only in the command that applied it.
type FolderUnit struct {
	home    string
	record  string
	folders *Folders

	mu    sync.Mutex
	plans map[contract.PlanID]*folderPlan
	keys  map[contract.StateKey]bool // every folder that a plan names
	last  *contract.Receipt
	// stayed are the files that an undo left; see SetLast.
	stayed []string
}

var _ contract.Unit = (*FolderUnit)(nil)

// NewFolderUnit returns the unit for one account. It reads nothing yet.
func NewFolderUnit(opts FolderOptions) (*FolderUnit, error) {
	for _, dir := range []string{opts.Home, opts.StateDir} {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" {
			return nil, fmt.Errorf("%w: the home folder and the state folder must be absolute paths", ErrInvalidConfig)
		}
	}
	return &FolderUnit{
		home: filepath.Clean(opts.Home), record: filepath.Join(opts.StateDir, RecordFilename), folders: NewFolders(),
		plans: map[contract.PlanID]*folderPlan{}, keys: map[contract.StateKey]bool{},
	}, nil
}

// ID returns contract.UnitWorkspace.
func (*FolderUnit) ID() contract.UnitID { return contract.UnitWorkspace }

// Provider returns the provider that the engine has to know for an apply.
func (u *FolderUnit) Provider() *Folders { return u.folders }

// SetLast tells the unit what the last apply in the journal of the kit left, or
// nil when the journal knows of none. Then a record that is there already is
// somebody else's, and Plan stops at it.
//
// stayed are the files that an undo left, because somebody had changed them after
// the kit wrote them. Plan stops at such a record too, and says why.
func (u *FolderUnit) SetLast(last *contract.Receipt, stayed []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.last, u.stayed = last, slices.Clone(stayed)
}

// recordStayed reports whether an undo left the record.
func (u *FolderUnit) recordStayed() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Contains(u.stayed, u.record)
}

// leftRecord returns what the last apply left in the record. known is false when
// no run of the journal wrote it.
func (u *FolderUnit) leftRecord() (after contract.Digest, known bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.last == nil {
		return "", false
	}
	for _, ch := range u.last.Changes {
		if ch.Target == u.record {
			after, known = ch.After, true
		}
	}
	return after, known
}

// Describe declares the record and the folders of every plan so far.
func (u *FolderUnit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeUser,
		DependsOn:      []contract.UnitID{contract.UnitTools, contract.UnitGitIdentity},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.record},
		OwnedStateKeys: slices.Sorted(maps.Keys(u.keys)),
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// plannedFolder is one folder with its value at the time of the plan.
type plannedFolder struct {
	key contract.StateKey
	now string
}

type folderPlan struct {
	before  FileState
	want    []byte // the record
	folders []plannedFolder
	chosen  []contract.ConfigKey
	blocked []string
}

func (b *folderPlan) block(format string, args ...any) {
	b.blocked = append(b.blocked, fmt.Sprintf(format, args...))
}

// folderRecord is the content of RecordFilename.
type folderRecord struct {
	Root    string   `toml:"root"`
	Subdirs []string `toml:"subdirs"`
}

func (r folderRecord) render() []byte {
	quoted := make([]string, len(r.Subdirs))
	for i, sub := range r.Subdirs {
		quoted[i] = strconv.Quote(sub)
	}
	return []byte("# Written by wskit workspace. To change the folders, use --config.\nroot = " + strconv.Quote(r.Root) +
		"\nsubdirs = [" + strings.Join(quoted, ", ") + "]\n")
}

// values returns the options of a person, or without any the ones of the last
// apply.
func (u *FolderUnit) values(in contract.Inputs, record FileState) (map[contract.ConfigKey]string, error) {
	values := map[contract.ConfigKey]string{}
	for _, key := range []contract.ConfigKey{ConfigKeyRoot, ConfigKeySubdirs} {
		if v, ok := in.Config[key]; ok {
			values[key] = v
		}
	}
	if len(values) > 0 || !record.Exists {
		return values, nil
	}
	r, err := readFolderRecord(u.record, record.Data)
	if err != nil {
		return nil, err
	}
	return map[contract.ConfigKey]string{ConfigKeyRoot: r.Root, ConfigKeySubdirs: strings.Join(r.Subdirs, ",")}, nil
}

// readFolderRecord reads the content of a record. The message of the TOML reader
// can repeat what the file holds, so the error names only the file and the line.
func readFolderRecord(path string, data []byte) (r folderRecord, err error) {
	if _, err := toml.Decode(string(data), &r); err != nil {
		var at toml.ParseError
		if errors.As(err, &at) && at.Position.Line > 0 {
			return r, fmt.Errorf("%w: %s, line %d has an error", ErrInvalidConfig, path, at.Position.Line)
		}
		return r, fmt.Errorf("%w: %s has an error", ErrInvalidConfig, path)
	}
	return r, nil
}

// RecordedFolders returns the root and the folders in it of the last apply, and
// the folders that an earlier apply made, for a part that works in the same
// folders. last is the last apply from the journal, or nil when the journal knows
// of none. stayed are the files that an undo left; see SetLast.
//
// The journal keeps only the digest of the record, so the record in stateDir
// names the folders only while it is exactly as the apply left it. When it is
// not, the error is ErrRecordChanged, and the folders are the ones that the runs
// in the journal made.
func RecordedFolders(stateDir string, last *contract.Receipt, stayed []string) ([]string, error) {
	path := filepath.Join(stateDir, RecordFilename)
	var left contract.Digest
	var made []string
	known := false
	if last != nil {
		for _, ch := range last.Changes {
			if ch.Target == path {
				left, known = ch.After, true
			}
			if folder, ok := strings.CutPrefix(ch.Target, folderLabel("")); ok && ch.After != "" {
				made = append(made, folder)
			}
		}
	}
	// The same look as in Plan and Verify, so that both accept the same record.
	record, err := (&OSHost{}).ReadFile(context.Background(), path)
	switch missing := err == nil && !record.Exists; {
	case missing && !known:
		return made, nil
	case !known && slices.Contains(stayed, path):
		return made, fmt.Errorf("%w: an earlier undo left %s, because it was changed after wskit wrote it", ErrRecordChanged, path)
	case !known:
		return made, fmt.Errorf("%w: %s is there, but the journal of wskit knows of no apply that wrote it", ErrRecordChanged, path)
	case missing:
		return made, fmt.Errorf("%w: %s is missing, and the last apply left it there", ErrRecordChanged, path)
	case err != nil:
		return made, fmt.Errorf("%w: %s cannot be read", ErrRecordChanged, path)
	case !record.Regular:
		return made, fmt.Errorf("%w: %s is a symlink or not a regular file, and the last apply left a file there", ErrRecordChanged, path)
	case digestBytes(record.Data) != left:
		return made, fmt.Errorf("%w: %s is not as the last apply left it", ErrRecordChanged, path)
	}
	r, err := readFolderRecord(path, record.Data)
	if err != nil {
		return made, err
	}
	folders := []string{r.Root}
	for _, sub := range r.Subdirs {
		folders = append(folders, filepath.Join(r.Root, sub))
	}
	for _, folder := range made { // an earlier apply can have made more
		if !slices.Contains(folders, folder) {
			folders = append(folders, folder)
		}
	}
	return folders, nil
}

func (u *FolderUnit) build(ctx context.Context, in contract.Inputs) (*folderPlan, error) {
	before, err := (&OSHost{}).ReadFile(ctx, u.record)
	if err != nil {
		return nil, err
	}
	b := &folderPlan{before: before}
	if before.Exists && !before.Regular {
		b.block("%s is a symlink or not a regular file; review it by hand", u.record)
		return b, nil
	}
	if _, known := u.leftRecord(); before.Exists && !known {
		if u.recordStayed() {
			b.block("an earlier undo left %s, because it was changed after wskit wrote it. So wskit does not replace it. Move it away, keep what you need from it, and start again", u.record)
			return b, nil
		}
		b.block("%s exists and wskit did not write it, so wskit does not replace it. Move it away first, and keep what you need from it", u.record)
		return b, nil
	}
	values, err := u.values(in, before)
	if err != nil {
		b.block("%v", err)
		return b, nil
	}
	if root, ok := strings.CutPrefix(values[ConfigKeyRoot], "~/"); ok {
		values[ConfigKeyRoot] = u.home + "/" + root
	}
	cfg, chosen, err := ParseConfig(filepath.Join(u.home, DefaultRootName), values)
	if err != nil && len(in.Config) == 0 { // the message can repeat what the record holds
		b.block("%s names a folder that wskit cannot use, and no apply wrote that. Take the change in it back", u.record)
		return b, nil
	}
	if err != nil {
		b.block("%v", err)
		return b, nil
	}
	if len(in.Config) > 0 {
		b.chosen = chosen
	}
	b.want = folderRecord{Root: cfg.Root, Subdirs: cfg.Subdirs}.render()
	paths := map[string]bool{cfg.Root: true}
	for _, sub := range cfg.Subdirs {
		addDirsUpTo(paths, cfg.Root, filepath.Join(cfg.Root, sub))
	}
	// Folders above the root that are missing are made too, so an undo knows them.
	for above := filepath.Dir(cfg.Root); above != "/"; above = filepath.Dir(above) {
		value, err := lookAt(ctx, contract.StateKey(above))
		if err != nil {
			return nil, err
		}
		if value != folderAbsent {
			break
		}
		paths[above] = true
	}
	for _, path := range slices.Sorted(maps.Keys(paths)) { // a folder comes before what is in it
		key := contract.StateKey(path)
		state, err := u.folders.Read(ctx, key)
		if err != nil {
			return nil, err
		}
		if state.Value == folderOther {
			b.block("%s is a link, is behind a link, or is not a folder. Name another place, or move it away first", path)
			return b, nil
		}
		if state.Value == folderThere {
			problem, err := unusable(path)
			if err != nil {
				return nil, err
			}
			if problem != "" { // what is in it cannot be looked at either
				b.block("%s", problem)
				return b, nil
			}
		}
		b.folders = append(b.folders, plannedFolder{key: key, now: state.Value})
	}
	return b, nil
}

// Plan previews the record and the folders.
func (u *FolderUnit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	b, err := u.build(ctx, in)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	p := contract.Plan{
		Unit: u.ID(), Changes: []contract.Change{}, NonDefaults: append([]contract.ConfigKey{}, b.chosen...),
		BlockedBy: append([]string{}, b.blocked...), CannotUndo: []string{},
	}
	if len(b.blocked) == 0 {
		p.Changes = append(p.Changes, fileChange(u.record, b.before, b.want))
		for _, f := range b.folders {
			there := digestBytes([]byte(folderThere))
			ch := contract.Change{Target: folderLabel(f.key), Action: contract.ActionNone, Before: there, After: there, Risk: contract.RiskLow}
			if f.now == folderAbsent {
				ch.Action, ch.Before = contract.ActionCreate, ""
			}
			p.Changes = append(p.Changes, ch)
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: encode the plan: %w", u.ID(), err)
	}
	p.Digest = digestBytes(raw)
	p.ID = contract.PlanID(folderPlanPrefix + string(p.Digest)[:folderPlanDigestLen])
	u.mu.Lock()
	defer u.mu.Unlock()
	u.plans[p.ID] = b
	for _, f := range b.folders {
		u.keys[f.key] = true
	}
	return p, nil
}

func (u *FolderUnit) lookup(id contract.PlanID) (*folderPlan, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.plans[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrPlanUnknown, id)
	}
	return b, nil
}

// Apply writes the record, and then makes each missing folder.
func (u *FolderUnit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if len(b.blocked) > 0 {
		return fmt.Errorf("apply %s: %w: %s", u.ID(), ErrPlanBlocked, strings.Join(b.blocked, "; "))
	}
	if err := verifyPreApplyFile(ctx, &OSHost{}, u.record, b.before); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	for _, f := range b.folders {
		state, err := u.folders.Read(ctx, f.key)
		if err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		if state.Value != f.now {
			return fmt.Errorf("apply %s: %w: %s", u.ID(), ErrPlanDrifted, f.key)
		}
	}
	if !b.before.Exists || !bytes.Equal(b.before.Data, b.want) {
		if err := tx.WriteFile(ctx, u.record, b.want, filePerm, contract.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), u.record, err)
		}
	}
	for _, f := range b.folders {
		if f.now == folderThere {
			continue
		}
		if err := tx.SetState(ctx, u.folders, f.key, contract.State{Value: folderThere}); err != nil {
			return fmt.Errorf("apply %s: %s: %w", u.ID(), f.key, err)
		}
	}
	return nil
}

// Verify checks the record and every folder.
func (u *FolderUnit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	return u.check(ctx, b)
}

func (u *FolderUnit) check(ctx context.Context, b *folderPlan) (contract.Result, error) {
	record := slices.Clone(b.blocked)
	if len(record) == 0 {
		now, err := (&OSHost{}).ReadFile(ctx, u.record)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		switch {
		case !now.Exists:
			record = append(record, u.record+" is missing: nothing was applied here yet, or somebody removed it")
		case !now.Regular || !bytes.Equal(now.Data, b.want):
			record = append(record, u.record+" was changed, or names other folders")
		}
	}
	var wrong []string
	for _, f := range b.folders {
		value, err := lookAt(ctx, f.key)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		switch value {
		case folderAbsent:
			wrong = append(wrong, string(f.key)+" is missing")
			continue
		case folderOther:
			wrong = append(wrong, string(f.key)+" is a link, is behind a link, or is not a folder")
			continue
		}
		problem, err := unusable(string(f.key))
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		if problem != "" {
			wrong = append(wrong, problem)
			break // what is in it cannot be looked at either
		}
	}
	res := contract.Result{Unit: u.ID(), Outcome: contract.OutcomeVerified, Checks: []contract.CheckResult{
		{Name: CheckManifest, OK: len(record) == 0, Detail: detailOrOK(record)},
		{Name: CheckDirs, OK: len(wrong) == 0, Detail: detailOrOK(wrong)},
	}}
	if len(record)+len(wrong) > 0 {
		res.Outcome = contract.OutcomeFailed
	}
	return res, nil
}

// VerifyLast is Verify, and it compares the record with the last apply in the
// journal too. Without options of a person, Verify knows the folders only from the
// record that it checks, so it cannot see an edit that names other folders.
func (u *FolderUnit) VerifyLast(ctx context.Context, p contract.Plan) (contract.Result, error) {
	res, err := u.Verify(ctx, p)
	if err != nil {
		return res, err
	}
	now, err := u.recordDigest(ctx)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	var problems []string
	if after, known := u.leftRecord(); !known && u.recordStayed() {
		problems = append(problems, "the folders cannot be confirmed, because an earlier undo left "+u.record+": it was changed after wskit wrote it")
	} else if !known {
		problems = append(problems, "the folders cannot be confirmed, because the journal of wskit knows of no apply")
	} else if after != now {
		problems = append(problems, u.record+" is not as the last apply left it")
	}
	if len(problems) > 0 {
		res.Outcome = contract.OutcomeFailed
	}
	res.Checks = append(res.Checks, contract.CheckResult{Name: CheckLastApply, OK: len(problems) == 0, Detail: detailOrOK(problems)})
	return res, nil
}

// recordDigest is empty when there is no record.
func (u *FolderUnit) recordDigest(ctx context.Context) (contract.Digest, error) {
	now, err := (&OSHost{}).ReadFile(ctx, u.record)
	if err != nil || !now.Exists {
		return "", err
	}
	return digestBytes(now.Data), nil
}

// Revert is not how the folders go back; see ErrJournalUndo.
func (u *FolderUnit) Revert(context.Context, contract.Tx, contract.Receipt) error {
	return fmt.Errorf("revert %s: %w", u.ID(), ErrJournalUndo)
}

// Status reports whether the folders of the last apply are there.
func (u *FolderUnit) Status(ctx context.Context) (contract.Status, error) {
	b, err := u.build(ctx, contract.Inputs{})
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	res, err := u.check(ctx, b)
	if err != nil {
		return contract.Status{}, err
	}
	st := contract.Status{Unit: u.ID(), Applied: res.Outcome == contract.OutcomeVerified, Drift: []string{}}
	for _, c := range res.Checks {
		if !c.OK {
			st.Drift = append(st.Drift, c.Detail)
		}
	}
	return st, nil
}

// StatusWithReceipt counts only an edited record as a difference. A folder that a
// person removed is no edit: the next apply makes it again.
func (u *FolderUnit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	st, err := u.Status(ctx)
	if err != nil {
		return contract.Status{}, err
	}
	st.Drift = []string{}
	if last == nil {
		return st, nil
	}
	live, err := u.recordDigest(ctx)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	for _, ch := range last.Changes {
		if ch.Target == u.record && ch.After != live {
			st.Drift = append(st.Drift, u.record+" is not as wskit left it")
		}
	}
	return st, nil
}
