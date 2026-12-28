package gitidentity

import (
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
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys of the unit.
const (
	ConfigKeyName  contract.ConfigKey = "git.name"
	ConfigKeyEmail contract.ConfigKey = "git.email"
)

// BlockID names the block of the unit in ~/.gitconfig.
const BlockID contract.BlockID = "wskit-git-identity"

// Files of the unit, below the home folder, and the lines that mark the block in
// the first one.
const (
	ConfigFilename   = ".gitconfig"
	IdentityFilename = ".gitconfig-wskit"
	BlockBegin       = "# BEGIN wskit-git-identity"
	BlockEnd         = "# END wskit-git-identity"
)

// Checks of Verify.
const (
	CheckBlock    contract.CheckName = "git-config-block"
	CheckIdentity contract.CheckName = "git-identity-file"
	CheckInUse    contract.CheckName = "git-identity-in-use"
	// CheckLastApply is only in VerifyLast.
	CheckLastApply contract.CheckName = "git-identity-last-apply"
)

const (
	filePerm        = fs.FileMode(0o600)
	maxValueBytes   = 200
	planIDPrefix    = "git-identity-"
	planIDDigestLen = 16
	detailOK        = "ok"
)

// Errors of the unit.
var (
	ErrInvalidHome  = errors.New("git-identity: the home folder must be an absolute path")
	ErrUnreadable   = errors.New("git-identity: Git cannot read this file")
	ErrUnknownPlan  = errors.New("git-identity: unknown plan")
	ErrBlocked      = errors.New("git-identity: the plan is blocked")
	ErrPlanDrifted  = errors.New("git-identity: a file changed since the plan")
	ErrNoFileTx     = errors.New("git-identity: the undo needs a transaction for files")
	errBlockMarkers = errors.New("the lines that mark the block of the kit are not there once each and in this order")
)

// Identity is who Git names in a commit.
type Identity struct {
	Name  string
	Email string
}

func (id Identity) empty() bool { return id == Identity{} }

// problems says what is wrong with the values.
func (id Identity) problems() []string {
	var out []string
	for _, v := range []struct {
		key   contract.ConfigKey
		value string
	}{{ConfigKeyName, id.Name}, {ConfigKeyEmail, id.Email}} {
		switch {
		case strings.TrimSpace(v.value) == "":
			out = append(out, string(v.key)+" is missing")
		case v.value != strings.TrimSpace(v.value) || len(v.value) > maxValueBytes || !utf8.ValidString(v.value) ||
			strings.ContainsAny(v.value, "<>") || strings.ContainsFunc(v.value, unicode.IsControl):
			out = append(out, fmt.Sprintf("%s must be one line of at most %d bytes, without < and > and without spaces around it", v.key, maxValueBytes))
		}
	}
	if len(out) > 0 {
		return out
	}
	local, domain, ok := strings.Cut(id.Email, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") || strings.ContainsFunc(id.Email, unicode.IsSpace) {
		out = append(out, string(ConfigKeyEmail)+" is not an email address")
	}
	return out
}

// file is what the unit keeps in IdentityFilename.
func (id Identity) file() []byte {
	return []byte("# Written by wskit git-identity.\n[user]\n\tname = " + quote(id.Name) + "\n\temail = " + quote(id.Email) + "\n")
}

// Block returns the block in ~/.gitconfig. It is the same for every identity.
// Git looks for the file next to the one that names it.
func Block() contract.ManagedBlock {
	return contract.ManagedBlock{ID: BlockID, Begin: BlockBegin, End: BlockEnd, Body: "[include]\n\tpath = " + IdentityFilename + "\n"}
}

// blockMarks returns the lines that name the block, by index.
func blockMarks(lines []string) []int {
	var marks []int
	for i, l := range lines {
		if slices.Contains(strings.Fields(l), string(BlockID)) {
			marks = append(marks, i)
		}
	}
	return marks
}

// withBlock returns content with the block in place, as the engine writes it.
func withBlock(content string) (string, error) {
	b := Block()
	block := b.Begin + "\n" + b.Body + b.End + "\n"
	lines := strings.SplitAfter(content, "\n")
	marks := blockMarks(lines)
	if len(marks) == 0 {
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		return content + block, nil
	}
	if len(marks) != 2 || strings.TrimRight(lines[marks[0]], "\r\n") != b.Begin || strings.TrimRight(lines[marks[1]], "\r\n") != b.End {
		return "", errBlockMarkers
	}
	if !strings.HasSuffix(lines[marks[1]], "\n") {
		block = strings.TrimSuffix(block, "\n")
	}
	return strings.Join(lines[:marks[0]], "") + block + strings.Join(lines[marks[1]+1:], ""), nil
}

// Options say which account the unit serves.
type Options struct {
	// Home is the home folder.
	Home string
	// ConfigHome is the folder of XDG_CONFIG_HOME. Git reads git/config there
	// before ~/.gitconfig. Empty is .config in the home folder.
	ConfigHome string
	// Ask asks Git which settings it reads in a folder. Without it the unit only
	// reads the files of Git, as when there is no Git here.
	Ask AskFunc
	// Folders returns the project folders of the account. Git is asked in each one
	// that is there, besides the home folder.
	Folders func() ([]string, error)
}

// Unit implements contract.Unit for contract.UnitGitIdentity.
type Unit struct {
	home      string
	config    string // ~/.gitconfig
	identity  string // ~/.gitconfig-wskit
	otherFile string // the file that Git reads before ~/.gitconfig
	ask       AskFunc
	folders   func() ([]string, error)

	mu    sync.Mutex
	plans map[contract.PlanID]*build
	last  *contract.Receipt
	// stayed are the files that an undo left; see SetLast.
	stayed []string
}

var _ contract.Unit = (*Unit)(nil)

// New returns the unit for one account. It reads nothing yet.
func New(opts Options) (*Unit, error) {
	if !filepath.IsAbs(opts.Home) || filepath.Clean(opts.Home) == "/" {
		return nil, ErrInvalidHome
	}
	configHome := opts.ConfigHome
	if !filepath.IsAbs(configHome) {
		configHome = filepath.Join(opts.Home, ".config")
	}
	u := &Unit{
		home:      filepath.Clean(opts.Home),
		config:    filepath.Join(opts.Home, ConfigFilename),
		identity:  filepath.Join(opts.Home, IdentityFilename),
		otherFile: filepath.Join(configHome, "git", "config"),
		ask:       opts.Ask,
		folders:   opts.Folders,
		plans:     map[contract.PlanID]*build{},
	}
	if u.ask == nil {
		u.ask = func(context.Context, string) ([]Reading, error) { return nil, ErrNoGit }
	}
	if u.folders == nil {
		u.folders = func() ([]string, error) { return nil, nil }
	}
	return u, nil
}

// SetLast tells the unit what the last apply in the journal of the kit left, or
// nil when the journal knows of none. What the journal does not know is somebody
// else's: then Plan stops at a file or at a block that is there already.
//
// stayed are the files that an undo left, because somebody had changed them after
// the kit wrote them. They are not the kit's either, and the messages say why.
func (u *Unit) SetLast(last *contract.Receipt, stayed []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.last, u.stayed = last, slices.Clone(stayed)
}

// leftByUndo reports whether an undo left path, and no run after it wrote it.
func (u *Unit) leftByUndo(path string) bool {
	if _, known := u.left(path); known {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Contains(u.stayed, path)
}

// left returns what the last apply left in path. known is false when no run of
// the journal wrote it.
func (u *Unit) left(path string) (after contract.Digest, known bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.last == nil {
		return "", false
	}
	for _, ch := range u.last.Changes {
		if ch.Target == path {
			after, known = ch.After, true
		}
	}
	return after, known
}

// ID returns contract.UnitGitIdentity.
func (*Unit) ID() contract.UnitID { return contract.UnitGitIdentity }

// Describe declares the two files.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeUser,
		DependsOn:      []contract.UnitID{contract.UnitAccounts},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.config, u.identity},
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// fileState is a file as the unit found it.
type fileState struct {
	exists bool
	plain  bool // a regular file and not a link
	mode   fs.FileMode
	data   []byte
}

// digest is empty for a file that is not there.
func (s fileState) digest() contract.Digest {
	if !s.exists {
		return ""
	}
	return digestBytes(s.data)
}

func readFile(path string) (fileState, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fileState{}, nil
	}
	if err != nil {
		return fileState{}, fmt.Errorf("inspect the file: %w", err)
	}
	s := fileState{exists: true, plain: info.Mode().IsRegular(), mode: info.Mode().Perm()}
	if !s.plain {
		return s, nil
	}
	if s.data, err = os.ReadFile(path); err != nil { //nolint:gosec // a Git file of the account itself
		return fileState{}, fmt.Errorf("read the file: %w", err)
	}
	return s, nil
}

// target is one file with what it should hold.
type target struct {
	path string
	now  fileState
	want []byte
}

func (t target) change() contract.Change {
	ch := contract.Change{Target: t.path, Action: contract.ActionReplace, Before: t.now.digest(), After: digestBytes(t.want), Risk: contract.RiskLow}
	switch {
	case !t.now.exists:
		ch.Action = contract.ActionCreate
	case ch.Before == ch.After:
		ch.Action = contract.ActionNone
	}
	return ch
}

// build is a plan with what Apply and Verify need.
type build struct {
	id Identity
	// identity comes first: Git never finds the include without its file.
	identity, config target
	keys             []contract.ConfigKey
	blocked          []string
	notes            []string
	// changed is set when the file of the kit is not as the last apply left it.
	// Then what is in it is somebody else's: it is never shown, and never taken
	// for the name and the address of the kit.
	changed bool
	// unknown is set when, because of that, nobody knows the name and the
	// address. Such a plan has no id and changes nothing.
	unknown bool
}

func (b *build) targets() []target {
	if b.unknown {
		return nil
	}
	return []target{b.identity, b.config}
}

// placed reports whether both files are there and the block is as the kit writes
// it.
func (b *build) placed() bool {
	return b.identity.now.plain && b.config.now.plain && string(b.config.now.data) == string(b.config.want)
}

func (u *Unit) build(ctx context.Context, in contract.Inputs) (*build, error) {
	b := &build{identity: target{path: u.identity}, config: target{path: u.config}}
	var err error
	for _, t := range []*target{&b.identity, &b.config} {
		if t.now, err = readFile(t.path); err != nil {
			return nil, err
		}
		if t.now.exists && !t.now.plain {
			b.blocked = append(b.blocked, t.path+" is a symlink or not a regular file; review it by hand")
		}
	}
	after, known := u.left(u.identity)
	b.changed = known && after != b.identity.now.digest()
	if b.changed {
		b.notes = []string{u.identity + " was changed since the last apply, so `apply` changes nothing. Take the change back first"}
	}
	b.id = Identity{Name: in.Config[ConfigKeyName], Email: in.Config[ConfigKeyEmail]}
	if b.id.empty() && b.changed {
		b.unknown = true
		b.blocked = append(b.blocked, u.foreign(b)...)
		return b, nil
	}
	if b.id.empty() {
		// Without values from a person, the ones that an earlier apply wrote stay.
		b.id = identityOf(b.identity.now.data)
	} else {
		b.keys = []contract.ConfigKey{ConfigKeyName, ConfigKeyEmail}
	}
	if b.id.empty() {
		b.blocked = append(b.blocked, "wskit does not know the name and the address yet. Write both into a file, as name and email under [git], and give it with --config")
	} else {
		b.blocked = append(b.blocked, b.id.problems()...)
	}
	b.identity.want = b.id.file()
	text, err := withBlock(string(b.config.now.data))
	if err != nil {
		b.blocked = append(b.blocked, u.config+": "+err.Error())
	}
	b.config.want = []byte(text)
	b.blocked = append(b.blocked, u.foreign(b)...)
	if len(b.blocked) > 0 || b.changed {
		return b, nil
	}
	if b.blocked, b.notes, err = u.conflicts(ctx, b.id, text, b.placed()); err != nil {
		return nil, err
	}
	return b, nil
}

// foreign names what is in the way and is not from the kit, because no run in its
// journal wrote it, or because somebody changed it and an undo left it.
func (u *Unit) foreign(b *build) []string {
	var out []string
	if _, known := u.left(u.identity); b.identity.now.exists && !known {
		if u.leftByUndo(u.identity) {
			out = append(out, "an earlier undo left "+u.identity+", because it was changed after wskit wrote it. So wskit does not replace it. Move it away, keep what you need from it, and start again")
		} else {
			out = append(out, u.identity+" exists and wskit did not write it, so wskit does not replace it. Move it away first, and keep what you need from it")
		}
	}
	marks := blockMarks(strings.SplitAfter(string(b.config.now.data), "\n"))
	if _, known := u.left(u.config); !known && len(marks) > 0 {
		if u.leftByUndo(u.config) {
			out = append(out, fmt.Sprintf("%s holds a block with the marks of wskit in lines %d to %d. An earlier undo left this file, because it was changed after wskit wrote it. "+
				"So wskit does not replace the block. Copy what you need from it to another place in the file, delete these lines with both marks, and start again",
				u.config, marks[0]+1, marks[len(marks)-1]+1))
		} else {
			out = append(out, u.config+" already holds a block with the lines `"+BlockBegin+"` and `"+BlockEnd+"`, and wskit did not write it: its journal knows of no such run. "+
				"wskit does not change it. Keep what you need from it, and take the block out first")
		}
	}
	return out
}

// identityOf reads the values back that file wrote.
func identityOf(data []byte) Identity {
	var id Identity
	settings, err := parseGitConfig(string(data))
	if err != nil {
		return id
	}
	for _, s := range settings {
		switch s.key {
		case gitUserName:
			id.Name = s.value
		case gitUserEmail:
			id.Email = s.value
		}
	}
	return id
}

// conflicts names what a person has in the files of Git that does not go
// together with id. Git takes the last value that it reads. So the block would
// override what comes before it, and what comes after it overrides the block.
// config is ~/.gitconfig with an unchanged block: an edit of the block itself is
// not a conflict but a difference, and the first check of Verify finds it.
//
// What comes after the block can be another file, so there Git itself is asked;
// see inUse. notes are what a person should know although nothing is wrong.
func (u *Unit) conflicts(ctx context.Context, id Identity, config string, placed bool) (problems, notes []string, err error) {
	// Only read, so a link is fine here.
	other, err := os.ReadFile(u.otherFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("read the settings of Git: %w", err)
	}
	var later []string // includes after the block, for when there is no Git to ask
	for _, file := range []struct{ path, text string }{{u.otherFile, string(other)}, {u.config, config}} {
		settings, err := parseGitConfig(file.text)
		if err != nil {
			problems = append(problems, file.path+": "+err.Error()+". Repair it first")
			continue
		}
		own := func(s setting) bool {
			return file.path == u.config && s.key == gitInclude && s.value == IdentityFilename
		}
		block := slices.IndexFunc(settings, own)
		for i, s := range settings {
			line := file.path + ", line " + strconv.Itoa(s.line)
			switch {
			case own(s):
			case s.includes() && (block < 0 || i < block):
				problems = append(problems, line+" makes Git read another file. That file can set another name for some folders, and wskit would override it. Set the name and the address by hand instead")
			case s.key == gitInclude:
				later = append(later, line+" makes Git read another file after the block of wskit, and that file can set another name. wskit cannot ask Git here which one it uses, so the name cannot be confirmed")
			case s.includes():
				later = append(later, "not checked: "+line+" makes Git read another file after the block of wskit where a condition holds, and that file can set another name. There is no Git here that wskit can ask which name it uses. Install Git, and run the command again")
			case (s.key == gitUserName && s.value != id.Name) || (s.key == gitUserEmail && s.value != id.Email):
				problems = append(problems, line+" sets "+s.key+" to another value, and wskit does not change it. Take that line out, or give wskit the same value")
			}
		}
	}
	if len(problems) > 0 {
		return problems, nil, nil
	}
	problems, notes, err = u.inUse(ctx, id, placed)
	if errors.Is(err, ErrNoGit) {
		return append(problems, later...), nil, nil
	}
	return problems, notes, err
}

// inUse asks Git, in the home folder and in every project folder, where the name
// and the address come from. When placed is set, that has to be the file of the
// kit. Before that, only what Git reads after the files of the account is in the
// way of the block. When there is no Git to ask, the error is ErrNoGit, and
// problems says what is wrong with the folders.
func (u *Unit) inUse(ctx context.Context, id Identity, placed bool) (problems, notes []string, err error) {
	folders, err := u.folders()
	if err != nil {
		problems = append(problems, "not checked in every project folder: "+err.Error()+". `wskit workspace verify` shows more")
	}
	for _, dir := range append([]string{u.home}, folders...) {
		info, err := os.Stat(dir)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
			continue // no commit is made there
		}
		if err != nil {
			problems = append(problems, "not checked: wskit cannot look into "+dir)
			continue
		}
		readings, err := u.ask(ctx, dir)
		if errors.Is(err, ErrGitFailed) {
			problems = append(problems, err.Error())
			continue
		}
		if err != nil {
			return problems, nil, err
		}
		problems = append(problems, u.elsewhere(dir, readings, id, placed)...)
		if !placed {
			continue
		}
		block := slices.IndexFunc(readings, u.fromKit)
		for _, r := range readings[block+1:] {
			if !r.conditional() {
				continue
			}
			note := "An include with a condition follows the block of wskit: " + u.place(r) + ". Where the condition holds, Git can use another name, and wskit cannot test that"
			if !slices.Contains(notes, note) {
				notes = append(notes, note)
			}
		}
	}
	return problems, notes, nil
}

// fromKit reports whether the setting is in the file of the kit. Without a place
// only the include of the block itself can be told.
func (u *Unit) fromKit(r Reading) bool {
	if !r.located() {
		return r.Key == gitInclude && r.Value == IdentityFilename
	}
	return r.file() == u.identity
}

// place is the file and the line that set r. Git names no line, so the file is
// read again. When the line is not there, it is only the file. It never repeats
// the setting.
func (u *Unit) place(r Reading) string {
	files := []string{r.file()}
	if !r.located() {
		files = []string{u.config, u.otherFile}
	}
	for _, path := range files {
		if !filepath.IsAbs(path) {
			continue
		}
		data, err := os.ReadFile(path) //nolint:gosec // a file that Git read for the account
		if err != nil {
			continue
		}
		settings, err := parseGitConfig(string(data))
		if err != nil {
			continue
		}
		if i := slices.IndexFunc(settings, func(s setting) bool { return s.key == r.Key && s.value == r.Value }); i >= 0 {
			return path + ", line " + strconv.Itoa(settings[i].line)
		}
	}
	return r.file()
}

// elsewhere names each name and address that Git does not take from the file of
// the kit in dir. It does not repeat the value. When Git cannot name the file,
// the value itself has to be the one of id.
func (u *Unit) elsewhere(dir string, readings []Reading, id Identity, placed bool) []string {
	last := map[string]Reading{}
	for _, r := range readings {
		last[r.Key] = r
	}
	want := map[string]string{gitUserName: id.Name, gitUserEmail: id.Email}
	var out []string
	for _, key := range []string{gitUserName, gitUserEmail} {
		switch r, set := last[key]; {
		case placed && !set:
			out = append(out, "in "+dir+", Git finds no "+key+", although the block of wskit is there")
		case set && !r.located():
			if placed && r.Value != want[key] {
				out = append(out, "in "+dir+", Git uses another "+key+" than the one of wskit, from "+r.file()+". Take it out there, or set the name and the address by hand instead")
			}
		case set && ((placed && !u.fromKit(r)) || (!placed && r.ofRepository())):
			out = append(out, "in "+dir+", Git takes "+key+" from "+r.file()+" and not from the block of wskit. Take it out there, or set the name and the address by hand instead")
		}
	}
	for _, key := range []string{"author.name", "author.email", "committer.name", "committer.email"} {
		if r, set := last[key]; set {
			out = append(out, "in "+dir+", "+r.file()+" sets "+key+", and Git uses that and not the block of wskit. Take it out there, or set the name and the address by hand instead")
		}
	}
	return out
}

// Plan previews the two files.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	b, err := u.build(ctx, in)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	p := contract.Plan{Unit: u.ID(), Changes: []contract.Change{}, NonDefaults: orEmpty(b.keys), BlockedBy: orEmpty(b.blocked), CannotUndo: []string{}}
	if len(b.blocked) == 0 {
		for _, t := range b.targets() {
			p.Changes = append(p.Changes, t.change())
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: encode the plan: %w", u.ID(), err)
	}
	p.Digest = digestBytes(raw)
	p.ID = contract.PlanID(planIDPrefix + string(p.Digest)[:planIDDigestLen])
	u.mu.Lock()
	defer u.mu.Unlock()
	u.plans[p.ID] = b
	return p, nil
}

func (u *Unit) lookup(id contract.PlanID) (*build, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.plans[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownPlan, id)
	}
	return b, nil
}

// Planned returns the name and the address that a plan writes, for its preview.
// There are none when the file of the kit was changed since the last apply,
// because then no apply writes anything. Notes says so.
func (u *Unit) Planned(id contract.PlanID) (Identity, bool) {
	b, err := u.lookup(id)
	if err != nil || b.id.empty() || b.changed {
		return Identity{}, false
	}
	return b.id, true
}

// Notes returns what a person should know about a plan that nothing blocks.
func (u *Unit) Notes(id contract.PlanID) []string {
	b, err := u.lookup(id)
	if err != nil {
		return nil
	}
	return slices.Clone(b.notes)
}

// Apply writes the file with the name and the address, and then the block.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if len(b.blocked) > 0 {
		return fmt.Errorf("apply %s: %w: %s", u.ID(), ErrBlocked, strings.Join(b.blocked, "; "))
	}
	if b.changed { // the engine asks for differences before, so this is a second guard
		return fmt.Errorf("apply %s: %w: %s", u.ID(), ErrPlanDrifted, u.identity)
	}
	for _, t := range b.targets() {
		now, err := readFile(t.path)
		if err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		if now.exists != t.now.exists || now.plain != t.now.plain || now.digest() != t.now.digest() {
			return fmt.Errorf("apply %s: %w: %s", u.ID(), ErrPlanDrifted, t.path)
		}
	}
	if b.identity.change().Action != contract.ActionNone {
		perm := filePerm
		if b.identity.now.exists {
			perm = b.identity.now.mode
		}
		owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
		if err := tx.WriteFile(ctx, u.identity, b.identity.want, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), u.identity, err)
		}
	}
	if b.config.change().Action != contract.ActionNone {
		if err := tx.EnsureBlock(ctx, u.config, Block()); err != nil {
			return fmt.Errorf("apply %s: add the block to %s: %w", u.ID(), u.config, err)
		}
	}
	return nil
}

// VerifyLast is Verify, and it compares with the last apply in the journal too.
// Without values from a person, Verify knows the name only from the file that it
// checks, so it cannot see an edit in the form of the kit.
func (u *Unit) VerifyLast(ctx context.Context, p contract.Plan) (contract.Result, error) {
	res, err := u.Verify(ctx, p)
	if err != nil {
		return res, err
	}
	now, err := readFile(u.identity)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	c := contract.CheckResult{Name: CheckLastApply, OK: true, Detail: detailOK}
	after, known := u.left(u.identity)
	_, block := u.left(u.config)
	var stayed []string
	for _, path := range []string{u.identity, u.config} {
		if u.leftByUndo(path) {
			stayed = append(stayed, path)
		}
	}
	switch {
	case len(stayed) > 0:
		c.OK, c.Detail = false, "the name and the address cannot be confirmed, because an earlier undo left "+strings.Join(stayed, " and ")+": it was changed after wskit wrote it"
	case !known || !block:
		c.OK, c.Detail = false, "the name and the address cannot be confirmed, because the journal of wskit knows of no apply"
	case after != now.digest():
		c.OK, c.Detail = false, u.identity+" is not as the last apply left it"
	}
	if !c.OK {
		res.Outcome = contract.OutcomeFailed
	}
	res.Checks = append(res.Checks, c)
	return res, nil
}

// Verify checks the block, the file, and that Git takes the name and the address
// from there.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	res := contract.Result{Unit: u.ID(), Outcome: contract.OutcomeVerified}
	check := func(name contract.CheckName, problems ...string) {
		c := contract.CheckResult{Name: name, OK: len(problems) == 0, Detail: detailOK}
		if !c.OK {
			c.Detail = strings.Join(problems, "; ")
			res.Outcome = contract.OutcomeFailed
		}
		res.Checks = append(res.Checks, c)
	}
	config, err := readFile(u.config)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	text, err := withBlock(string(config.data))
	placed := err == nil && config.plain && text == string(config.data)
	if placed {
		check(CheckBlock)
	} else {
		check(CheckBlock, u.config+" does not hold the block of the kit, or the block was changed")
	}
	if err != nil {
		text = string(config.data)
	}
	identity, err := readFile(u.identity)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if b.id.empty() || !identity.plain || string(identity.data) != string(b.id.file()) {
		check(CheckIdentity, u.identity+" is missing or was changed")
	} else {
		check(CheckIdentity)
	}
	if b.unknown {
		check(CheckInUse, "not checked, because "+u.identity+" was changed since the last apply")
		return res, nil
	}
	if b.id.empty() {
		check(CheckInUse, "no name and no address are set by wskit")
		return res, nil
	}
	problems, notes, err := u.conflicts(ctx, b.id, text, placed && identity.plain)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	check(CheckInUse, problems...)
	if len(problems) == 0 && len(notes) > 0 {
		res.Checks[len(res.Checks)-1].Detail = strings.Join(notes, "; ")
	}
	return res, nil
}

// Revert brings both files back as they were before the run of r. It changes
// nothing when one of them is not as that run left it. The commands of an
// account use the undo of the engine instead, which can also take the block
// alone out of a file that a person edited.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	files, ok := tx.(contract.FileTx)
	if !ok {
		return fmt.Errorf("revert %s: %w", u.ID(), ErrNoFileTx)
	}
	type step struct {
		path string
		now  contract.Digest
		data []byte
	}
	var steps []step
	for _, ch := range slices.Backward(r.Changes) {
		if ch.Target != u.config && ch.Target != u.identity {
			continue // a note about an attribute, not a file
		}
		now, err := readFile(ch.Target)
		if err != nil {
			return fmt.Errorf("revert %s: %w", u.ID(), err)
		}
		if now.digest() == ch.Before {
			continue // an earlier try did it
		}
		if now.digest() != ch.After || (now.exists && !now.plain) {
			return fmt.Errorf("revert %s: %w: %s", u.ID(), ErrPlanDrifted, ch.Target)
		}
		data, err := files.ReadBackup(ctx, r.RunID, ch.Target)
		if err != nil {
			return fmt.Errorf("revert %s: read the saved copy of %s: %w", u.ID(), ch.Target, err)
		}
		steps = append(steps, step{path: ch.Target, now: now.digest(), data: data})
	}
	for _, s := range steps {
		if err := files.ReplaceFile(ctx, s.path, s.now, s.data); err != nil {
			return fmt.Errorf("revert %s: %s: %w", u.ID(), s.path, err)
		}
	}
	return nil
}

// Status reports whether the name and the address of the kit are in place.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	p, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	res, err := u.Verify(ctx, p)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	st := contract.Status{Unit: u.ID(), Applied: res.Outcome == contract.OutcomeVerified}
	for _, c := range res.Checks {
		if !c.OK {
			st.Drift = append(st.Drift, c.Detail)
		}
	}
	return st, nil
}

// StatusWithReceipt is Status without differences while no run of the kit wrote
// here: then nothing can differ from what the kit left. After a run it also finds
// another name or address that a person wrote into the file of the kit.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	st, err := u.Status(ctx)
	if err != nil {
		return contract.Status{}, err
	}
	if last == nil {
		st.Drift = []string{}
		return st, nil
	}
	now, err := readFile(u.identity)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	for _, ch := range last.Changes {
		if ch.Target == u.identity && ch.After != now.digest() && len(st.Drift) == 0 {
			st.Drift = append(st.Drift, u.identity+" was changed")
		}
	}
	return st, nil
}

func digestBytes(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func orEmpty[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}
