package searchprivacy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	// KeyFolders names the folders with projects: full paths with commas between
	// them.
	KeyFolders contract.ConfigKey = "indexing.project_folders"

	// OSMacOS is the platform name of macOS in contract.PlatformFacts.
	OSMacOS = "macos"

	// DefaultStateDir holds the record. It uses the canonical /private/var,
	// because /var is a link on macOS.
	DefaultStateDir = "/private/var/db/agent-workstation-kit/indexing"
	// RecordFilename is the record that undo reads.
	RecordFilename = "search-privacy.json"

	// SettingsPlace is where a person finds the list.
	SettingsPlace = "System Settings, Spotlight, Search Privacy"
	// UndoFirst stands before the step that is still open after an apply.
	UndoFirst = "If you began the undo of this part, finish that first and add nothing. Otherwise:"
	// OnlyListChecked says what an apply checks and what it does not.
	OnlyListChecked = "The apply checks only that the folders are in the list. The search forgets their files later. The command indexing verify says whether it still finds some"

	// CheckRecord is the check that the earlier state is recorded.
	CheckRecord contract.CheckName = "indexing.earlier_state"
	// CheckList is the check that a folder is in the list.
	CheckList contract.CheckName = "indexing.search_privacy"
	// CheckSearch is the check that the search finds nothing in a folder.
	CheckSearch contract.CheckName = "indexing.search_finds_nothing"
	// CheckNamed is the check that the named folders are the same as at the apply.
	CheckNamed contract.CheckName = "indexing.named_folders"

	targetPrefix = "search-privacy:"
)

// ListState says whether the search leaves a folder out.
type ListState string

// The states of a folder.
const (
	StateLeftOut  ListState = "left_out"
	StateInSearch ListState = "in_search"
	StateNotKnown ListState = "not_known"
)

// Sentinel errors of the unit.
var (
	ErrInvalidConfig = errors.New("indexing: invalid configuration")
	// ErrPlanDrifted reports that the Mac no longer fits the approved plan.
	ErrPlanDrifted = errors.New("indexing: the Mac changed since the preview")
	// ErrNothingToUndo reports that the kit named no folder on this Mac.
	ErrNothingToUndo = errors.New("indexing: the kit has not left a folder out of the search on this Mac")
	// ErrRecordInvalid reports a record that cannot be used.
	ErrRecordInvalid = errors.New("indexing: the record of the project folders is not valid")
	// ErrNeedsAdministrator reports something that only an administrator reads.
	ErrNeedsAdministrator = fmt.Errorf("indexing: %w", managed.ErrNeedsAdministrator)
	errNoFileTx           = errors.New("indexing: the transaction cannot replace files")
)

// Search reads the search of macOS. It has no way to change it.
type Search interface {
	Excluded(ctx context.Context, volume string) ([]string, error)
	Off(ctx context.Context, volume string) (bool, error)
	Found(ctx context.Context, folder string) (int, error)
}

// Options configure a Unit. The zero value is the real Mac.
type Options struct {
	// Search reads the search of macOS; nil uses mdutil and mdfind.
	Search Search
	// StateDir is the folder of the record; empty is DefaultStateDir.
	StateDir string
	// Root is a test root in front of every path that the unit reads.
	Root string
	// MountPoint finds the volume of a path; nil asks the system.
	MountPoint func(path string) (string, error)
}

// Unit implements contract.Unit and engine.RootRevertUnit for
// contract.UnitIndexing. The preview and the approved run can be two processes.
type Unit struct {
	opts       Options
	search     Search
	mountPoint func(string) (string, error)

	mu sync.Mutex
	// approved are the questions of the approved undo that this process runs.
	approved []string
}

var _ contract.Unit = (*Unit)(nil)

// New returns a Unit.
func New(opts Options) *Unit {
	u := &Unit{opts: opts, search: opts.Search, mountPoint: opts.MountPoint}
	if u.search == nil {
		u.search = &darwin.SearchPrivacy{Runner: platform.OSCommandRunner{}}
	}
	if u.mountPoint == nil {
		u.mountPoint = darwin.MountPoint
	}
	return u
}

// RecordPath returns the path of the record.
func (u *Unit) RecordPath() string {
	dir := u.opts.StateDir
	if dir == "" {
		dir = DefaultStateDir
	}
	return path.Join(dir, RecordFilename)
}

// ID returns contract.UnitIndexing.
func (u *Unit) ID() contract.UnitID { return contract.UnitIndexing }

// Describe returns the static description of the unit.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitBaseline},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.RecordPath()},
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// FolderState is one project folder as the unit found it.
type FolderState struct {
	Path  string    `json:"path"`
	State ListState `json:"state"`
	// By is the entry of the list that leaves the folder out.
	By string `json:"by,omitempty"`
}

// Assessment is what the unit found.
type Assessment struct {
	// Skip is the reason why the unit does nothing here; empty means it acts.
	Skip    string        `json:"skip,omitempty"`
	Folders []FolderState `json:"folders"`
	// Notes name what a person must know.
	Notes []string `json:"notes"`
}

// ToAdd returns the folders that a person adds to the list.
func (a Assessment) ToAdd() []string {
	names := []string{}
	for _, f := range a.Folders {
		if f.State == StateInSearch {
			names = append(names, f.Path)
		}
	}
	return names
}

// Shown is the name of a folder as a person can find it. A name with a sign that
// nobody sees, or with a blank that is easy to overlook, stands in quotation marks
// and shows the sign as its number. The health check prints it without a change.
func Shown(folder string) string {
	hidden := func(r rune) bool { return r != ' ' && !unicode.IsPrint(r) }
	if strings.TrimSpace(folder) != folder || strings.Contains(folder, "  ") || strings.ContainsFunc(folder, hidden) {
		return strconv.Quote(folder)
	}
	return folder
}

// AddStep says in words how a person leaves folders out of the search.
func AddStep(folders []string) string {
	names := make([]string, 0, len(folders))
	for _, folder := range folders {
		names = append(names, Shown(folder))
	}
	return "Open " + SettingsPlace + ". Click +, and add: " + strings.Join(names, ", ") + ". This needs no restart. Entries that are there already stay."
}

// Assess reads which project folders the search leaves out. It changes
// nothing. Without administrator rights the state of a folder is not known.
func (u *Unit) Assess(ctx context.Context, in contract.Inputs) (Assessment, error) {
	s, err := u.survey(ctx, in)
	return s.Assessment, err
}

// survey is an Assessment with what it was made from.
type survey struct {
	Assessment
	named []namedFolder
	views []folderView
}

func skipped(reason string, notes ...string) survey {
	return survey{Assessment: Assessment{Skip: reason, Folders: []FolderState{}, Notes: append([]string{}, notes...)}}
}

func (u *Unit) survey(ctx context.Context, in contract.Inputs) (survey, error) {
	if err := ctx.Err(); err != nil {
		return survey{}, fmt.Errorf("assess %s: %w", u.ID(), err)
	}
	if in.Platform.OS != OSMacOS {
		return skipped("this part is only for macOS"), nil
	}
	names, err := parseFolders(in.Config[KeyFolders])
	if err != nil {
		return survey{}, err
	}
	if len(names) == 0 {
		return skipped("no folder with projects is named. Name them in the file of --config, under [indexing], as project_folders"), nil
	}
	out := survey{Assessment: Assessment{Folders: []FolderState{}, Notes: []string{}}}
	folders := make([]string, 0, len(names))
	for _, name := range names {
		folder, found, err := u.resolve(name)
		if err != nil {
			return survey{}, err
		}
		out.named = append(out.named, namedFolder{Path: name, Folder: folder})
		if !found {
			out.Notes = append(out.Notes, Shown(name)+" does not exist yet. Run this again when it does.")
			continue
		}
		folders = append(folders, folder)
	}
	needed, err := u.outermost(folders)
	if err != nil {
		return survey{}, fmt.Errorf("assess %s: %w", u.ID(), err)
	}
	for _, n := range out.named {
		for _, above := range needed {
			if n.Folder == "" {
				continue
			}
			covered, err := u.coveredBy(n.Folder, above)
			if err != nil {
				return survey{}, fmt.Errorf("assess %s: %w", u.ID(), err)
			}
			if covered {
				out.Notes = append(out.Notes, Shown(n.Path)+" needs no entry of its own, because "+Shown(above)+" covers it.")
			}
		}
	}
	seen := u.newLook()
	for _, folder := range needed {
		v, err := seen.folder(ctx, folder)
		if err != nil {
			return survey{}, fmt.Errorf("assess %s: %w", u.ID(), err)
		}
		if v.state.off {
			out.Notes = append(out.Notes, "The search of macOS is off for the volume of "+Shown(folder)+", so there is nothing to leave out. Run this again when somebody turns it on.")
			continue
		}
		out.views = append(out.views, v)
		out.Folders = append(out.Folders, FolderState{Path: v.path, State: v.live(), By: v.by})
	}
	if len(out.views) == 0 {
		return skipped("no project folder needs it now", out.Notes...), nil
	}
	return out, nil
}

func (v folderView) live() ListState {
	switch {
	case v.state.listErr != nil:
		return StateNotKnown
	case v.by != "":
		return StateLeftOut
	default:
		return StateInSearch
	}
}

// listError turns a list that the kit could not read into an error of the unit.
func listError(err error) error {
	if errors.Is(err, darwin.ErrSearchListNeedsAdministrator) {
		return fmt.Errorf("%w: %w", ErrNeedsAdministrator, err)
	}
	return err
}

// prepared is a plan together with the record it writes.
type prepared struct {
	plan         contract.Plan
	assessment   Assessment
	recordBefore []byte
	recordAfter  []byte
}

// prepare builds the plan. approved holds the states of an approved plan: a
// folder that a person added to the list after the preview counts as it was in
// the preview, because adding it is what the preview asked for.
func (u *Unit) prepare(ctx context.Context, in contract.Inputs, approved map[string]contract.Digest) (prepared, error) {
	now, err := u.survey(ctx, in)
	if err != nil {
		return prepared{}, err
	}
	a, views := now.Assessment, now.views
	plan := contract.Plan{
		Unit: u.ID(), Changes: []contract.Change{}, NonDefaults: []contract.ConfigKey{},
		BlockedBy: []string{}, CannotUndo: []string{},
	}
	if a.Skip != "" {
		outcome := contract.OutcomeSkipped
		plan.Outcome = &outcome
		plan.BlockedBy = []string{strings.Join(append([]string{a.Skip}, a.Notes...), ". ")}
		plan.ID = planID("skip", nil, plan.BlockedBy)
		plan.Digest = digestBytes([]byte(plan.ID))
		return prepared{plan: plan, assessment: a}, nil
	}
	earlier, raw, err := u.readRecord()
	if err != nil {
		return prepared{}, err
	}

	folders := make([]recordedFolder, 0, len(views))
	rows := make([]contract.Change, 0, len(views))
	for _, v := range views {
		if v.state.listErr != nil {
			return prepared{}, listError(v.state.listErr)
		}
		state := v.live()
		if state == StateLeftOut && approved[v.path] == stateDigest(StateInSearch) {
			state = StateInSearch
		}
		rows = append(rows, contract.Change{
			Target: targetPrefix + v.path, Action: contract.ActionNone,
			Before: stateDigest(state), After: stateDigest(StateLeftOut), Risk: contract.RiskLow,
		})
		f, known := earlier.find(v.path)
		if !known {
			f = recordedFolder{Path: v.path, Volume: v.volume, LeftOutBefore: state == StateLeftOut}
		}
		folders = append(folders, f)
	}
	kept, err := u.stillListed(ctx, earlier, folders)
	if err != nil {
		return prepared{}, err
	}
	for _, f := range kept {
		a.Notes = append(a.Notes, Shown(f.Path)+" is not part of this plan any more. An earlier run recorded it, so the undo still names it.")
	}
	next, err := encodeRecord(now.named, append(folders, kept...))
	if err != nil {
		return prepared{}, err
	}

	plan.Changes = append([]contract.Change{recordChange(u.RecordPath(), raw, next)}, rows...)
	if len(a.ToAdd()) > 0 {
		outcome := contract.OutcomeDeferred
		plan.Outcome = &outcome
	}
	plan.ID = planID("apply", plan.Changes, nil)
	plan.Digest = digestBytes([]byte(plan.ID))
	return prepared{plan: plan, assessment: a, recordBefore: raw, recordAfter: next}, nil
}

// stillListed returns the recorded folders that nobody names any more and that
// the undo still has to name.
func (u *Unit) stillListed(ctx context.Context, earlier record, now []recordedFolder) ([]recordedFolder, error) {
	var kept []recordedFolder
	for _, f := range earlier.Folders {
		if slices.ContainsFunc(now, func(n recordedFolder) bool { return n.Path == f.Path }) {
			continue
		}
		found, err := u.lookAtRecorded(ctx, u.newLook(), f)
		if err != nil {
			return nil, err
		}
		if found != entryGone {
			kept = append(kept, f)
		}
	}
	return kept, nil
}

func recordChange(target string, before, after []byte) contract.Change {
	ch := contract.Change{Target: target, Action: contract.ActionNone, After: digestBytes(after), Risk: contract.RiskLow}
	if before == nil {
		ch.Action = contract.ActionCreate
		return ch
	}
	ch.Before = digestBytes(before)
	if !bytes.Equal(before, after) {
		ch.Action = contract.ActionReplace
	}
	return ch
}

// Plan reads the Mac and returns the record that the unit would write. The
// outcome is deferred while a person still has to add a folder.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	p, err := u.prepare(ctx, in, nil)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	return p.plan, nil
}

// again prepares the plan from the staged inputs once more and compares it
// with the approved one, so a change by somebody else stops the run.
func (u *Unit) again(ctx context.Context, p contract.Plan) (prepared, error) {
	if p.Unit != u.ID() || p.StagedInputs == nil {
		return prepared{}, fmt.Errorf("%w: the plan has no staged inputs", ErrPlanDrifted)
	}
	approved := map[string]contract.Digest{}
	for _, ch := range p.Changes {
		if folder, ok := strings.CutPrefix(ch.Target, targetPrefix); ok {
			approved[folder] = ch.Before
		}
	}
	now, err := u.prepare(ctx, *p.StagedInputs, approved)
	if err != nil {
		return prepared{}, err
	}
	if now.plan.ID != p.ID || !slices.Equal(now.plan.Changes, p.Changes) {
		return prepared{}, ErrPlanDrifted
	}
	return now, nil
}

// CheckPreconditions reads the Mac again under the engine's locks.
func (u *Unit) CheckPreconditions(ctx context.Context, p contract.Plan) error {
	if _, err := u.again(ctx, p); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	return nil
}

// Apply records the earlier state and hands the folders over to a person. It
// never changes the search.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	now, err := u.again(ctx, p)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if now.assessment.Skip != "" {
		return nil
	}
	for _, note := range now.assessment.Notes {
		tx.Emit(contract.Event{Unit: u.ID(), Kind: contract.EventWarning, Text: note})
	}
	if !bytes.Equal(now.recordBefore, now.recordAfter) {
		if err := u.replaceRecord(ctx, tx, now.recordBefore, now.recordAfter); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}
	if add := now.assessment.ToAdd(); len(add) > 0 {
		tx.Emit(contract.Event{Unit: u.ID(), Step: contract.StepApply, Kind: contract.EventHandover, Text: AddStep(add)})
	} else {
		tx.Emit(contract.Event{Unit: u.ID(), Step: contract.StepApply, Kind: contract.EventWarning, Text: OnlyListChecked})
	}
	return nil
}

func (u *Unit) replaceRecord(ctx context.Context, tx contract.Tx, before, after []byte) error {
	files, ok := tx.(contract.FileTx)
	if !ok {
		return errNoFileTx
	}
	var beforeDigest contract.Digest
	if before != nil {
		beforeDigest = digestBytes(before)
	}
	if err := files.ReplaceFile(ctx, u.RecordPath(), beforeDigest, after); err != nil {
		return fmt.Errorf("write the record of the project folders: %w", err)
	}
	return nil
}

// Verify checks the record and the list against the plan. While a person still
// has to add a folder, the outcome is deferred, as in the plan.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	res := contract.Result{Unit: u.ID(), Outcome: contract.OutcomeVerified, Checks: []contract.CheckResult{}}
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped {
		res.Outcome = contract.OutcomeSkipped
		return res, nil
	}
	missing := contract.OutcomeFailed
	if p.Outcome != nil && *p.Outcome == contract.OutcomeDeferred {
		missing = contract.OutcomeDeferred
	}
	seen := u.newLook()
	for _, ch := range p.Changes {
		folder, isFolder := strings.CutPrefix(ch.Target, targetPrefix)
		if !isFolder {
			continue
		}
		v, err := seen.folder(ctx, folder)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		check := listCheck(v)
		switch {
		case check.OK:
		case v.live() == StateNotKnown:
			// A list that nobody can read is no step for a person.
			missing = contract.OutcomeFailed
			res.Outcome = missing
		default:
			res.Outcome = missing
		}
		res.Checks = append(res.Checks, check)
	}
	_, raw, err := u.readRecord()
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	check := contract.CheckResult{Name: CheckRecord, Detail: "the state from before is recorded"}
	check.OK = raw != nil && slices.ContainsFunc(p.Changes, func(ch contract.Change) bool {
		return ch.Target == u.RecordPath() && ch.After == digestBytes(raw)
	})
	if !check.OK {
		check.Detail = "the record of the state from before is missing or different"
		res.Outcome = contract.OutcomeFailed
	}
	res.Checks = append(res.Checks, check)
	return res, nil
}

func listCheck(v folderView) contract.CheckResult {
	check := contract.CheckResult{Name: CheckList}
	switch v.live() {
	case StateLeftOut:
		check.OK = true
		check.Detail = Shown(v.path) + " is in the list " + SettingsPlace
		if !v.named {
			check.Detail = Shown(v.path) + " is left out by the entry " + Shown(v.by)
		}
	case StateInSearch:
		check.Detail = Shown(v.path) + " is not in the list. " + AddStep([]string{v.path})
	default:
		check.Detail = Shown(v.path) + ": " + v.state.listErr.Error()
	}
	return check
}

// lastApply is how the folders of the last apply are now.
type lastApply struct {
	found bool
	views []folderView
	// changes name what is not as at the last apply.
	changes []string
}

// lastApply looks at the folders in the record. A link in the option that leads
// somewhere else now is a change, and the recorded folder is the one that counts.
func (u *Unit) lastApply(ctx context.Context) (lastApply, error) {
	if err := ctx.Err(); err != nil {
		return lastApply{}, fmt.Errorf("read the folders of the last apply: %w", err)
	}
	r, raw, err := u.readRecord()
	if err != nil || raw == nil {
		return lastApply{}, err
	}
	out := lastApply{found: true}
	const again = " Preview the apply again"
	var folders []string
	for _, n := range r.Named {
		now, there, err := u.resolve(n.Path)
		switch {
		case errors.Is(err, ErrInvalidConfig):
			out.changes = append(out.changes, Shown(n.Path)+" is not as at the last apply and cannot be left out now: "+err.Error())
		case err != nil:
			return lastApply{}, err
		case there && n.Folder == "":
			out.changes = append(out.changes, Shown(n.Path)+" did not exist at the last apply and exists now."+again)
		case there && !u.same(now, n.Folder):
			out.changes = append(out.changes, Shown(n.Path)+" led to "+Shown(n.Folder)+" at the last apply, and leads to "+Shown(now)+" now."+again)
		}
		if n.Folder != "" {
			folders = append(folders, n.Folder)
		}
	}
	var existing []string
	for _, folder := range folders {
		if _, there, err := u.resolve(folder); err != nil && !errors.Is(err, ErrInvalidConfig) {
			return lastApply{}, err
		} else if !there && err == nil {
			continue
		}
		existing = append(existing, folder)
	}
	outer, err := u.outermost(existing)
	if err != nil {
		return lastApply{}, err
	}
	seen := u.newLook()
	for _, folder := range outer {
		v, err := seen.folder(ctx, folder)
		if err != nil {
			return lastApply{}, err
		}
		if v.state.off {
			continue
		}
		if _, recorded := r.find(folder); !recorded {
			// The search was off for its volume at the last apply.
			out.changes = append(out.changes, "The search of macOS is on again for "+Shown(folder)+"."+again)
			continue
		}
		out.views = append(out.views, v)
	}
	return out, nil
}

// VerifyCurrent checks the folders of the last apply, as Check does.
func (u *Unit) VerifyCurrent(ctx context.Context) (contract.Result, error) {
	last, err := u.lastApply(ctx)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !last.found {
		return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeFailed, Checks: []contract.CheckResult{
			{Name: CheckRecord, Detail: ErrNothingToUndo.Error()},
		}}, nil
	}
	res, err := u.checkViews(ctx, last.views)
	if err != nil {
		return contract.Result{}, err
	}
	for _, change := range last.changes {
		res.Outcome = contract.OutcomeFailed
		res.Checks = append(res.Checks, contract.CheckResult{Name: CheckNamed, Detail: change})
	}
	if len(res.Checks) == 0 {
		// Nothing is wrong.
		res.Checks = append(res.Checks, contract.CheckResult{
			Name: CheckList, OK: true, Detail: "no folder of the last apply is in the search: each one is gone, or the search is off for its volume",
		})
	}
	return res, nil
}

// PersonStep returns the exact words of the step that the last apply left to a
// person, or empty text when nothing is left to do. An undo comes first: a person
// can have removed the folders for it already.
func (u *Unit) PersonStep(ctx context.Context) (string, error) {
	last, err := u.lastApply(ctx)
	if err != nil || len(last.changes) > 0 {
		return "", err // a change needs another apply, and that one names the step
	}
	var add []string
	for _, v := range last.views {
		if v.live() == StateInSearch {
			add = append(add, v.path)
		}
	}
	if len(add) == 0 {
		return "", nil
	}
	return UndoFirst + " " + AddStep(add), nil
}

// Check checks the project folders of in without a plan and changes nothing.
// It asks the list, and it asks the search itself. The outcome is deferred when
// the answer is not certain: only an administrator can read the list, and macOS
// can take a while to forget the files of a folder.
func (u *Unit) Check(ctx context.Context, in contract.Inputs) (contract.Result, string, error) {
	now, err := u.survey(ctx, in)
	if err != nil {
		return contract.Result{}, "", fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if now.Skip != "" {
		return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeSkipped, Checks: []contract.CheckResult{}},
			strings.Join(append([]string{now.Skip}, now.Notes...), ". "), nil
	}
	res, err := u.checkViews(ctx, now.views)
	return res, "", err
}

func (u *Unit) checkViews(ctx context.Context, views []folderView) (contract.Result, error) {
	res := contract.Result{Unit: u.ID(), Outcome: contract.OutcomeVerified, Checks: []contract.CheckResult{}}
	failed, waits := false, false
	for _, v := range views {
		list := listCheck(v)
		found := u.searchCheck(ctx, v)
		if err := ctx.Err(); err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		res.Checks = append(res.Checks, list, found)
		switch v.live() {
		case StateLeftOut:
			waits = waits || !found.OK
		case StateInSearch:
			failed = true
		default:
			// Another account can read the list. Nobody can read a list that
			// the kit does not understand.
			failed = failed || !found.OK || !errors.Is(v.state.listErr, darwin.ErrSearchListNeedsAdministrator)
			waits = true
		}
	}
	switch {
	case failed:
		res.Outcome = contract.OutcomeFailed
	case waits:
		res.Outcome = contract.OutcomeDeferred
	}
	return res, nil
}

func (u *Unit) searchCheck(ctx context.Context, v folderView) contract.CheckResult {
	check := contract.CheckResult{Name: CheckSearch, OK: true}
	n, err := u.search.Found(ctx, u.hostPath(v.path))
	switch {
	case err != nil:
		check.Detail = Shown(v.path) + ": the search gave no answer, so only the list counts"
	case n == 0:
		check.Detail = Shown(v.path) + ": the search finds no file that this account may read"
	case v.live() == StateLeftOut:
		check.OK = false
		check.Detail = fmt.Sprintf("%s: the search still finds %d files. macOS can need a while to forget them; check again later", Shown(v.path), n)
	default:
		check.OK = false
		check.Detail = fmt.Sprintf("%s: the search finds %d files", Shown(v.path), n)
	}
	return check
}

// Status reports whether the kit named folders here and which of them the
// search does not leave out.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	last, err := u.lastApply(ctx)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	st := contract.Status{Unit: u.ID(), Applied: last.found, Drift: append([]string{}, last.changes...)}
	for _, v := range last.views {
		switch v.live() {
		case StateNotKnown:
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), listError(v.state.listErr))
		case StateInSearch:
			st.Drift = append(st.Drift, Shown(v.path)+" is not in the list "+SettingsPlace)
		}
	}
	return st, nil
}

func planID(kind string, changes []contract.Change, notes []string) contract.PlanID {
	h := sha256.New()
	_, _ = h.Write([]byte(kind))
	for _, ch := range changes {
		_, _ = h.Write([]byte("\x00" + ch.Target + "\x00" + string(ch.Action) + "\x00" + string(ch.Before) + "\x00" + string(ch.After)))
	}
	for _, note := range notes {
		_, _ = h.Write([]byte("\x01" + note))
	}
	return contract.PlanID("indexing-" + kind + "-" + hex.EncodeToString(h.Sum(nil))[:16])
}

func stateDigest(s ListState) contract.Digest { return digestBytes([]byte(s)) }

func digestBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}
