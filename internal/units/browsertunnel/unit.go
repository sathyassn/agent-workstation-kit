package browsertunnel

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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/block"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Files of the part, below the home folder. The first and the third belong to the
// kit. In the other two it keeps one block.
const (
	HookFilename  = ".local/bin/wskit-browser-hook"
	ShellFilename = ".zshenv"
	HostsFilename = ".ssh/config.d/agent-workstations"
	SSHFilename   = ".ssh/config"
)

// The blocks of the part.
const (
	HookBlockID    contract.BlockID = "wskit-browser-tunnel-hook"
	IncludeBlockID contract.BlockID = "wskit-browser-tunnel-include"

	blockBegin = "# BEGIN "
	blockEnd   = "# END "
)

// Checks of Verify.
const (
	CheckHook        contract.CheckName = "browser-hook"
	CheckShell       contract.CheckName = "browser-hook-in-shells"
	CheckHosts       contract.CheckName = "ssh-entries"
	CheckSSH         contract.CheckName = "ssh-entries-in-use"
	CheckProgram     contract.CheckName = "wskit-program"
	CheckOptionsKept contract.CheckName = "options-of-the-last-apply"
	// CheckLastApply is only in VerifyLast.
	CheckLastApply contract.CheckName = "browser-tunnel-last-apply"
)

const (
	hookPerm   = fs.FileMode(0o700)
	hostsPerm  = fs.FileMode(0o600)
	folderPerm = fs.FileMode(0o700)
	detailOK   = "ok"

	osLinux = "linux"

	// matchAll ends the last entry of the person.
	matchAll = "Match all\n"
	// askTime bounds one question to ssh about its settings.
	askTime = 10 * time.Second

	// FetchWord makes the hook file hand an address over instead of keeping one.
	FetchWord = "fetch"
)

// Errors of the unit.
var (
	ErrUnknownPlan = errors.New("browser-tunnel: unknown plan")
	ErrBlocked     = errors.New("browser-tunnel: something stands in the way")
	ErrPlanChanged = errors.New("browser-tunnel: the account changed since the preview")
	ErrJournalUndo = errors.New("browser-tunnel: the undo of this part comes from its journal")
)

// HookBlock is the block in ~/.zshenv. zsh reads that file in every shell, also in
// those of programs.
func HookBlock() contract.ManagedBlock {
	return contract.ManagedBlock{
		ID: HookBlockID, Begin: blockBegin + string(HookBlockID), End: blockEnd + string(HookBlockID),
		Body: "if [ -n \"${SSH_CONNECTION:-}\" ]; then\n  export BROWSER=\"$HOME/" + HookFilename + "\"\nfi\n",
	}
}

// IncludeBlock is the block in ~/.ssh/config. It stands at the end, so the entries
// of the person come first and win. "Match all" ends the last of them.
func IncludeBlock() contract.ManagedBlock {
	return contract.ManagedBlock{
		ID: IncludeBlockID, Begin: blockBegin + string(IncludeBlockID), End: blockEnd + string(IncludeBlockID),
		Body: matchAll + "  Include config.d/agent-workstations\n",
	}
}

// Blocks are the blocks of the part by file name.
func Blocks() map[string]contract.ManagedBlock {
	return map[string]contract.ManagedBlock{ShellFilename: HookBlock(), filepath.Base(SSHFilename): IncludeBlock()}
}

// hook is what the hook file holds.
type hook struct {
	program string // wskit
	alias   string
	limit   int
}

// The program and the alias hold no character that a shell reads in another way. printf is
// part of the shell, so the address does not stand on one more command line.
func (h hook) file() []byte {
	return []byte("#!/bin/sh\n" +
		"# Written by wskit browser-tunnel. A program calls this file with the address of\n" +
		"# a sign-in, and your own machine fetches that address with it over SSH.\n" +
		"if [ \"${1:-}\" = " + FetchWord + " ]; then\n" +
		"  shift\n" +
		"  exec '" + h.program + "' tunnel fetch -- \"$@\"\n" +
		"fi\n" +
		"if [ \"$#\" -ne 1 ]; then\n" +
		"  echo 'wskit-browser-hook: give one address' >&2\n" +
		"  exit 2\n" +
		"fi\n" +
		"printf '%s\\n' \"$1\" | '" + h.program + "' tunnel hook --host '" + h.alias + "' --time-limit " + strconv.Itoa(h.limit) + "\n")
}

var hookLine = regexp.MustCompile(`(?m)^printf '%s\\n' "\$1" \| '([^'\n]+)' tunnel hook --host '([^'\n]+)' --time-limit ([0-9]+)$`)

// readHook reads back what file wrote, and nothing else.
func readHook(data []byte) (hook, bool) {
	m := hookLine.FindSubmatch(data)
	if m == nil {
		return hook{}, false
	}
	h := hook{program: string(m[1]), alias: string(m[2])}
	var err error
	if h.limit, err = parseTimeout(string(m[3])); err != nil || ValidateAlias(h.alias) != nil || ValidateProgram(h.program) != nil {
		return hook{}, false
	}
	return h, string(h.file()) == string(data)
}

// Options say which account the unit serves.
type Options struct {
	Home string
	// OS is linux or macos. Only linux has the hook.
	OS string
	// Program is the path of wskit for the hook file. Empty is this program.
	Program string
	// Settings asks ssh where it would connect to. That opens nothing.
	Settings SettingsReader
}

// Unit implements contract.Unit for contract.UnitBrowserTunnel.
type Unit struct {
	home, os, program string
	settings          SettingsReader

	mu     sync.Mutex
	inputs map[contract.PlanID]contract.Inputs
	last   *contract.Receipt
	// stayed are the files that an undo left; see SetLast.
	stayed []string
}

var _ contract.Unit = (*Unit)(nil)

// New returns the unit for one account. It reads nothing yet.
func New(o Options) (*Unit, error) {
	if !filepath.IsAbs(o.Home) || filepath.Clean(o.Home) == "/" {
		return nil, fmt.Errorf("%w: the home folder must be an absolute path", ErrInvalidConfig)
	}
	if o.Settings == nil {
		return nil, fmt.Errorf("%w: the unit needs Settings", ErrInvalidConfig)
	}
	if o.Program == "" {
		var err error
		if o.Program, err = os.Executable(); err != nil {
			return nil, fmt.Errorf("find the program wskit: %w", err)
		}
	}
	return &Unit{
		home: filepath.Clean(o.Home), os: o.OS, program: o.Program, settings: o.Settings,
		inputs: map[contract.PlanID]contract.Inputs{},
	}, nil
}

// SetLast tells the unit what the last apply in the journal left, or nil when the
// journal knows of none. stayed are the files that an undo left, because somebody
// had changed them after the kit wrote them. What the journal does not know is
// somebody else's, and Plan stops at it.
func (u *Unit) SetLast(last *contract.Receipt, stayed []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.last, u.stayed = last, slices.Clone(stayed)
}

// left returns what the last apply left in path. known is false when no run of the
// journal wrote it. after is empty when the run took it away.
func (u *Unit) left(path string) (after contract.Digest, known bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return leftBy(u.last, path)
}

func leftBy(last *contract.Receipt, path string) (after contract.Digest, known bool) {
	if last == nil {
		return "", false
	}
	for _, ch := range last.Changes {
		if ch.Target == path {
			after, known = ch.After, true
		}
	}
	return after, known
}

// has says whether the last apply left the half with this file here. The file and
// the block that names it come and go together, so the file speaks for both.
func has(last *contract.Receipt, file string) bool {
	after, _ := leftBy(last, file)
	return after != ""
}

func (u *Unit) leftByUndo(path string) bool {
	if _, known := u.left(path); known {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Contains(u.stayed, path)
}

// ID returns contract.UnitBrowserTunnel.
func (*Unit) ID() contract.UnitID { return contract.UnitBrowserTunnel }

func (u *Unit) path(name string) string { return filepath.Join(u.home, name) }

// Describe names the files. On a Mac the hook is not among them.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	paths := []string{u.path(HostsFilename)}
	shared := []string{SSHFilename}
	if u.os == osLinux {
		paths = append(paths, u.path(HookFilename))
		shared = append(shared, ShellFilename)
	}
	for _, name := range shared {
		// The engine refuses a link, and the part never writes to one.
		if info, err := os.Lstat(u.path(name)); err != nil || info.Mode().IsRegular() {
			paths = append(paths, u.path(name))
		}
	}
	return contract.Description{
		Unit: u.ID(), Scope: contract.ScopeUser, DependsOn: []contract.UnitID{}, Capabilities: []contract.Capability{},
		OwnedPaths: paths, OwnedStateKeys: []contract.StateKey{}, Irreversible: []string{}, DeclaredEnv: []string{},
	}, nil
}

// fileState is a file as the unit found it.
type fileState struct {
	exists bool
	plain  bool // a regular file and not a link
	mode   fs.FileMode
	data   []byte
}

func (s fileState) digest() contract.Digest {
	if !s.exists {
		return ""
	}
	return digest(s.data)
}

func digest(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func readFile(path string) (fileState, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fileState{}, nil
	}
	if err != nil {
		return fileState{}, fmt.Errorf("look at the file: %w", err)
	}
	s := fileState{exists: true, plain: info.Mode().IsRegular(), mode: info.Mode().Perm()}
	if !s.plain {
		return s, nil
	}
	if s.data, err = os.ReadFile(path); err != nil { //nolint:gosec // a file of the account itself
		return fileState{}, fmt.Errorf("read the file: %w", err)
	}
	return s, nil
}

// target is one file with what it should hold.
type target struct {
	path  string
	check contract.CheckName
	// block is set for a file of the person.
	block *contract.ManagedBlock
	perm  fs.FileMode
	// on is false when the part takes its file or its block away.
	on   bool
	now  fileState
	want []byte
	// gone is set when the file is not there afterwards.
	gone bool
}

func (t target) change() contract.Change {
	ch := contract.Change{Target: t.path, Action: contract.ActionReplace, Before: t.now.digest(), Risk: contract.RiskLow}
	if !t.gone {
		ch.After = digest(t.want)
	}
	switch {
	case ch.Before == ch.After:
		ch.Action = contract.ActionNone
	case !t.now.exists:
		ch.Action = contract.ActionCreate
	case t.gone:
		ch.Action = contract.ActionRemove
	}
	return ch
}

// build is a plan with what Apply and Verify need.
type build struct {
	targets []target
	hook    hook
	hosts   []Workstation
	keys    []contract.ConfigKey
	blocked []string
	// foreign names what no run in the journal wrote. It blocks a plan. Verify leaves
	// it out, because during an apply the journal does not know the new files yet.
	foreign []string
	notes   []string
	// lost are the files of the kit that hold its options and that somebody changed
	// since. Without them and without --config nobody knows the options.
	lost []string
	// skipped is why the part does nothing here.
	skipped string
}

const noOptions = "wskit does not know yet what to set up here. Write `alias` (on a workstation that agents run on) or `workstations` " +
	"(on the machine with your browser) under [browser_tunnel] into a file, and give it with --config"

// options are what a person asks for, or else what the last apply wrote.
func (u *Unit) options(in contract.Inputs, b *build) error {
	c, given, err := ParseConfig(in.Config)
	if err != nil {
		return err
	}
	if given {
		b.hook, b.hosts = hook{program: u.program, alias: c.Alias, limit: c.TimeoutSeconds}, c.Workstations
		for _, key := range Keys() {
			if _, ok := in.Config[key]; ok {
				b.keys = append(b.keys, key)
			}
		}
		return nil
	}
	for _, name := range []string{HookFilename, HostsFilename} {
		after, known := u.left(u.path(name))
		if !known || after == "" {
			continue
		}
		now, err := readFile(u.path(name))
		if err != nil {
			return err
		}
		ok := now.plain && now.digest() == after
		if ok && name == HookFilename {
			b.hook, ok = readHook(now.data)
		} else if ok {
			b.hosts, ok = readHosts(now.data)
		}
		if !ok {
			b.lost = append(b.lost, u.path(name))
		}
	}
	return nil
}

func (u *Unit) build(ctx context.Context, in contract.Inputs) (*build, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("prepare: %w", err)
	}
	b := &build{}
	if err := u.options(in, b); err != nil {
		return nil, err
	}
	if len(b.lost) > 0 {
		b.notes = []string{strings.Join(b.lost, " and ") + " was changed or removed since the last apply, so `apply` changes nothing. Take the change back first"}
		return b, nil
	}
	noHook := ""
	switch {
	case b.hook.alias == "":
	case u.os != osLinux:
		noHook = "alias does nothing here, because the hook is only for a workstation with Ubuntu"
	case in.Topology == contract.TopologySeparate || in.Config[ConfigKeyTopology] == string(contract.TopologySeparate):
		noHook = "alias does nothing here, because the agents have an account of their own. The address of a sign-in is private to that account, and you connect with yours"
	}
	if noHook != "" {
		b.hook.alias = ""
	}
	if err := u.addTargets(ctx, b); err != nil {
		return nil, err
	}
	switch {
	case b.hook.alias != "" || len(b.hosts) > 0:
	case noHook != "":
		b.skipped = noHook
	case len(b.keys) == 0:
		b.skipped = noOptions
	}
	if b.skipped == "" && noHook != "" {
		b.notes = append(b.notes, noHook+".")
	}
	if slices.ContainsFunc(b.targets, func(t target) bool { return !t.on && t.change().Action != contract.ActionNone }) {
		b.skipped = "" // something of an earlier apply goes
	}
	if b.skipped != "" {
		b.targets = nil
	}
	u.addNotes(b)
	return b, nil
}

func (u *Unit) addNotes(b *build) {
	if b.hook.alias != "" {
		b.notes = append(b.notes, "In a new zsh that starts over SSH, a program that opens a page prints a command instead. You run that command on your own machine.")
	}
	for _, w := range b.hosts {
		b.notes = append(b.notes, "SSH connects "+w.Alias+" to "+w.Address()+".")
	}
}

// addTargets plans both halves. The file comes before the block that names it, and
// it goes after the block.
func (u *Unit) addTargets(ctx context.Context, b *build) error {
	includeBlock, hookBlock := IncludeBlock(), HookBlock()
	halves := [][2]target{{
		{path: u.path(HostsFilename), check: CheckHosts, perm: hostsPerm, on: len(b.hosts) > 0, want: renderHosts(b.hosts)},
		{path: u.path(SSHFilename), check: CheckSSH, block: &includeBlock, on: len(b.hosts) > 0},
	}}
	if u.os == osLinux {
		halves = append(halves, [2]target{
			{path: u.path(HookFilename), check: CheckHook, perm: hookPerm, on: b.hook.alias != "", want: b.hook.file()},
			{path: u.path(ShellFilename), check: CheckShell, block: &hookBlock, on: b.hook.alias != ""},
		})
	}
	for _, half := range halves {
		file, shared := half[0], half[1]
		if file.on && file.check == CheckHook {
			if err := ValidateProgram(b.hook.program); err != nil {
				b.blocked = append(b.blocked, "the hook cannot name the program wskit: "+err.Error())
			}
			if err := ValidateProgram(file.path); err != nil {
				b.blocked = append(b.blocked, "programs cannot call the hook: "+err.Error())
			}
		}
		u.mu.Lock()
		known := has(u.last, file.path)
		u.mu.Unlock()
		for _, t := range []*target{&file, &shared} {
			keep, err := u.look(ctx, t, b, known)
			if err != nil {
				return err
			}
			if !keep { // there is nothing of the kit to take away
				continue
			}
			b.targets = append(b.targets, *t)
		}
		if n := len(b.targets); !file.on && n > 1 && b.targets[n-1].path == shared.path && b.targets[n-2].path == file.path {
			b.targets[n-1], b.targets[n-2] = b.targets[n-2], b.targets[n-1]
		}
	}
	return nil
}

// look reads the file of t and finds out what it holds afterwards. keep is false
// when the part has nothing to do with it. known says that the last apply left this
// half here.
func (u *Unit) look(ctx context.Context, t *target, b *build, known bool) (keep bool, err error) {
	if !t.on && !known {
		return false, nil
	}
	if t.now, err = readFile(t.path); err != nil {
		return false, err
	}
	if t.now.exists && !t.now.plain {
		b.blocked = append(b.blocked, t.path+" is a link or no plain file, so wskit leaves it alone. Look at it yourself")
		return true, nil
	}
	if t.block == nil {
		t.gone = !t.on
		if t.on && t.now.exists && !known {
			b.foreign = append(b.foreign, u.foreignFile(t.path))
		}
		return true, nil
	}
	return true, u.lookAtBlock(ctx, t, b, known)
}

func (u *Unit) lookAtBlock(ctx context.Context, t *target, b *build, known bool) error {
	text := string(t.now.data)
	if !t.on {
		next, err := block.Remove(text, t.block.ID)
		if err != nil {
			b.blocked = append(b.blocked, t.path+": "+err.Error())
		}
		t.want, t.gone = []byte(next), !t.now.exists
		return nil
	}
	next, err := block.Ensure(text, *t.block)
	if err != nil {
		b.blocked = append(b.blocked, t.path+": "+err.Error())
		return nil
	}
	t.want = []byte(next)
	found, err := block.Find(text, t.block.ID)
	if err != nil {
		return fmt.Errorf("%s: %w", t.path, err)
	}
	if found != "" && !known {
		b.foreign = append(b.foreign, u.foreignBlock(t.path, *t.block))
	}
	if t.check != CheckSSH {
		return nil
	}
	own, err := block.Remove(text, t.block.ID)
	if err != nil {
		return fmt.Errorf("%s: %w", t.path, err)
	}
	// This is what ssh reads after the apply, with the entries in place of the Include line.
	config := strings.Replace(next, t.block.Body, matchAll+string(renderHosts(b.hosts))+matchAll, 1)
	// Lines of the person can read the file of the kit too, such as `Include config.d/*`.
	// Until the apply it holds the entries of the last one, and they are not in the way.
	file, err := readFile(u.path(HostsFilename))
	if err != nil {
		return err
	}
	was, _ := readHosts(file.data)
	for _, w := range b.hosts {
		if line := ownEntry(own, w.Alias); line > 0 {
			b.blocked = append(b.blocked, fmt.Sprintf("%s has an entry of yours for %s in line %d, and SSH would use that one. "+
				"Leave %s out of workstations: `wskit tunnel auth` works with your entry too", t.path, w.Alias, line, w.Alias))
			continue
		}
		if reason := u.leadsElsewhere(ctx, config, w, was); reason != "" {
			b.blocked = append(b.blocked, t.path+": "+reason)
		}
	}
	return nil
}

// leadsElsewhere asks ssh itself where it would connect for w with these settings. An
// entry of the person such as `Host *` comes first and wins. The answer is empty when ssh
// would connect to w, or still to the entry that the kit wrote for it before, in was.
func (u *Unit) leadsElsewhere(ctx context.Context, config string, w Workstation, was []Workstation) string {
	out, err := u.ask(ctx, config, w.Alias)
	if err != nil {
		return fmt.Sprintf("ssh cannot say where it would connect for %s, so wskit does not add it: %v. Run `ssh -G %s` and look at the message", w.Alias, err, w.Alias)
	}
	got := Workstation{Alias: w.Alias}
	for _, line := range splitLines(out) {
		switch key, value, _ := cutSpace(line); key {
		case "hostname":
			got.HostName = value
		case "user":
			got.User = value
		}
	}
	what := w.differs(got)
	if what == "" || slices.ContainsFunc(was, func(o Workstation) bool { return o.Alias == w.Alias && o.differs(got) == "" }) {
		return ""
	}
	return fmt.Sprintf("for %s, another entry of yours gives SSH %s. It comes first, so SSH would use it. "+
		"Change that `Host` or `Match` entry, or leave %s out of workstations", w.Alias, what, w.Alias)
}

// differs says what of got, the answer of ssh, is not as w wants it. An account that w
// does not name can be any.
func (w Workstation) differs(got Workstation) string {
	switch {
	case got.HostName != w.HostName:
		return "the address " + strconv.QuoteToASCII(got.HostName) + " and not " + w.HostName
	case w.User != "" && got.User != w.User:
		return "the account " + strconv.QuoteToASCII(got.User) + " and not " + w.User
	}
	return ""
}

// ask runs `ssh -G` with config in place of ~/.ssh/config. ssh reads it from a file that
// only this account can open and that is removed again. The answer is not kept, because
// config can include files that the apply changes.
func (u *Unit) ask(ctx context.Context, config, alias string) (string, error) {
	f, err := os.CreateTemp("", "wskit-ssh-config-")
	if err != nil {
		return "", fmt.Errorf("make a file for ssh: %w", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.WriteString(config)
	if err := errors.Join(err, f.Close()); err != nil {
		return "", fmt.Errorf("write a file for ssh: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, askTime)
	defer cancel()
	return u.settings(ctx, []string{"-F", f.Name(), alias})
}

func (u *Unit) foreignFile(path string) string {
	if u.leftByUndo(path) {
		return "an earlier undo left " + path + ", because it was changed after wskit wrote it. So wskit does not replace it. Move it away, keep what you need from it, and start again"
	}
	return path + " exists and wskit did not write it, so wskit does not replace it. Move it away first, and keep what you need from it"
}

func (u *Unit) foreignBlock(path string, b contract.ManagedBlock) string {
	why := "wskit did not write it: its journal knows of no such run"
	if u.leftByUndo(path) {
		why = "an earlier undo left this file, because it was changed after wskit wrote it"
	}
	return path + " holds a block with the lines `" + b.Begin + "` and `" + b.End + "`, and " + why +
		". So wskit does not replace it. Keep what you need from it, delete the block with both lines, and start again"
}

// Plan previews the files.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	b, err := u.build(ctx, in)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	p, err := b.plan()
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.inputs[p.ID] = in
	return p, nil
}

func (b *build) plan() (contract.Plan, error) {
	p := contract.Plan{
		Unit: contract.UnitBrowserTunnel, Changes: []contract.Change{}, NonDefaults: append([]contract.ConfigKey{}, b.keys...),
		BlockedBy: append(append([]string{}, b.blocked...), b.foreign...), CannotUndo: []string{},
	}
	if b.skipped != "" {
		outcome := contract.OutcomeSkipped
		p.Outcome, p.BlockedBy = &outcome, append(p.BlockedBy, b.skipped)
	}
	if len(p.BlockedBy) == 0 {
		for _, t := range b.targets {
			p.Changes = append(p.Changes, t.change())
		}
	}
	raw, err := json.Marshal(struct {
		Plan contract.Plan
		Lost []string
	}{p, b.lost})
	if err != nil {
		return p, fmt.Errorf("encode the plan: %w", err)
	}
	p.Digest = digest(raw)
	p.ID = contract.PlanID(p.Unit.String() + "-" + string(p.Digest)[:16])
	return p, nil
}

// again prepares the plan p of this process once more.
func (u *Unit) again(ctx context.Context, p contract.Plan) (*build, contract.Plan, error) {
	u.mu.Lock()
	in, ok := u.inputs[p.ID]
	u.mu.Unlock()
	if !ok || p.Unit != u.ID() {
		return nil, contract.Plan{}, fmt.Errorf("%w: %s", ErrUnknownPlan, p.ID)
	}
	b, err := u.build(ctx, in)
	if err != nil {
		return nil, contract.Plan{}, err
	}
	now, err := b.plan()
	return b, now, err
}

// Notes are lines for a person about a plan of this process.
func (u *Unit) Notes(ctx context.Context, p contract.Plan) ([]string, error) {
	b, _, err := u.again(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("notes of %s: %w", u.ID(), err)
	}
	return b.notes, nil
}

// Apply writes the files in the order of the plan.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	fail := func(err error) error { return fmt.Errorf("apply %s: %w", u.ID(), err) }
	b, now, err := u.again(ctx, p)
	switch {
	case err != nil:
		return fail(err)
	case len(now.BlockedBy) > 0:
		return fail(fmt.Errorf("%w: %s", ErrBlocked, strings.Join(now.BlockedBy, "; ")))
	case now.ID != p.ID:
		return fail(ErrPlanChanged)
	case len(b.lost) > 0: // the engine asks for differences before, so this is a second guard
		return fail(fmt.Errorf("%w: %s", ErrPlanChanged, strings.Join(b.lost, ", ")))
	}
	for _, t := range b.targets {
		if t.change().Action == contract.ActionNone {
			continue
		}
		if err := t.write(ctx, tx); err != nil {
			return fail(fmt.Errorf("change %s: %w", t.path, err))
		}
	}
	return nil
}

func (t target) write(ctx context.Context, tx contract.Tx) error {
	switch {
	case t.gone:
		return tx.Remove(ctx, t.path) //nolint:wrapcheck // the caller names the file
	case !t.on:
		return tx.RemoveBlock(ctx, t.path, t.block.ID) //nolint:wrapcheck // the caller names the file
	}
	if err := os.MkdirAll(filepath.Dir(t.path), folderPerm); err != nil {
		return fmt.Errorf("make the folder: %w", err)
	}
	if t.block != nil {
		return tx.EnsureBlock(ctx, t.path, *t.block) //nolint:wrapcheck // the caller names the file
	}
	return tx.WriteFile(ctx, t.path, t.want, t.perm, contract.Owner{UID: os.Getuid(), GID: os.Getgid()}) //nolint:wrapcheck // the caller names the file
}

// Verify checks the files, and that the hook can start wskit.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	b, _, err := u.again(ctx, p)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	return b.result(), nil
}

func (b *build) result() contract.Result {
	res := contract.Result{Unit: contract.UnitBrowserTunnel, Outcome: contract.OutcomeVerified, Checks: []contract.CheckResult{}}
	check := func(name contract.CheckName, problem string) {
		c := contract.CheckResult{Name: name, OK: problem == "", Detail: problem}
		if c.OK {
			c.Detail = detailOK
		} else {
			res.Outcome = contract.OutcomeFailed
		}
		res.Checks = append(res.Checks, c)
	}
	if b.skipped != "" {
		res.Outcome = contract.OutcomeSkipped
		return res
	}
	for _, path := range b.lost {
		check(CheckOptionsKept, path+" was changed or removed after wskit wrote it")
	}
	for _, t := range b.targets {
		check(t.check, t.problem())
		if t.check == CheckHook && t.on {
			check(CheckProgram, runnable(b.hook.program))
		}
	}
	for _, reason := range b.blocked {
		check(CheckOptionsKept, reason)
	}
	return res
}

func (t target) problem() string {
	differs := t.change().Action != contract.ActionNone
	switch {
	case !differs && t.on && t.perm != 0 && t.now.mode != t.perm:
		return fmt.Sprintf("%s has the rights %04o. Run `chmod %04o %s`", t.path, t.now.mode, t.perm, t.path)
	case !differs:
		return ""
	case t.block == nil && t.on:
		return t.path + " is missing or is not as wskit writes it"
	case t.on:
		return t.path + " does not hold the block of wskit, or the block was changed"
	default:
		return t.path + " still holds something of an earlier apply"
	}
}

func runnable(program string) string {
	info, err := os.Stat(program)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return program + ", which the hook starts, is not there or cannot run. Run `wskit browser-tunnel apply` with your options again"
	}
	return ""
}

// VerifyLast is Verify, and it compares with the last apply in the journal too.
func (u *Unit) VerifyLast(ctx context.Context, p contract.Plan) (contract.Result, error) {
	b, _, err := u.again(ctx, p)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	res := b.result()
	var stayed, unknown []string
	for _, name := range []string{HookFilename, ShellFilename, HostsFilename, SSHFilename} {
		if u.leftByUndo(u.path(name)) {
			stayed = append(stayed, u.path(name))
		}
	}
	for _, t := range b.targets {
		after, known := u.left(t.path)
		if t.on && (!known || (t.block == nil && after != t.now.digest())) {
			unknown = append(unknown, t.path)
		}
	}
	c := contract.CheckResult{Name: CheckLastApply}
	switch {
	case len(stayed) > 0:
		c.Detail = "an earlier undo left " + strings.Join(stayed, " and ") + ": it was changed after wskit wrote it"
	case len(unknown) > 0:
		c.Detail = "not confirmed: the last apply that the journal of wskit knows of did not leave " + strings.Join(unknown, " and ") + " like this"
	case b.skipped != "" || len(b.lost) > 0:
		return res, nil
	default:
		c.OK, c.Detail = true, detailOK
	}
	if !c.OK {
		res.Outcome = contract.OutcomeFailed
	}
	res.Checks = append(res.Checks, c)
	return res, nil
}

// Revert is not used: the journal takes the files back.
func (u *Unit) Revert(context.Context, contract.Tx, contract.Receipt) error { return ErrJournalUndo }

// Status says whether everything is in place.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	u.mu.Lock()
	last := u.last
	u.mu.Unlock()
	return u.StatusWithReceipt(ctx, last)
}

// StatusWithReceipt is Status with the last apply of the journal. Drift names what
// that apply wrote and somebody changed since. The engine asks for it before every
// apply, and refuses one that would write over such a change.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	fail := func(err error) (contract.Status, error) {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	b, err := u.build(ctx, contract.Inputs{})
	if err != nil {
		return fail(err)
	}
	st := contract.Status{Unit: u.ID(), Applied: b.result().Outcome == contract.OutcomeVerified, Drift: []string{}}
	for _, half := range []struct {
		file, shared string
		block        contract.ManagedBlock
	}{{HostsFilename, SSHFilename, IncludeBlock()}, {HookFilename, ShellFilename, HookBlock()}} {
		file, shared := u.path(half.file), u.path(half.shared)
		if !has(last, file) {
			continue
		}
		now, err := readFile(file)
		if err != nil {
			return fail(err)
		}
		if after, _ := leftBy(last, file); !now.plain || now.digest() != after {
			st.Drift = append(st.Drift, file+" was changed or removed after wskit wrote it")
		}
		if now, err = readFile(shared); err != nil {
			return fail(err)
		}
		// Lines of the person around the block are no difference.
		if text, err := block.Ensure(string(now.data), half.block); !now.plain || err != nil || text != string(now.data) {
			st.Drift = append(st.Drift, "the block of wskit in "+shared+" was changed or removed")
		}
	}
	st.Applied = st.Applied && len(st.Drift) == 0
	return st, nil
}

// RuntimeDir is the folder that systemd makes for an account while it is signed in. It
// follows from the account and not from XDG_RUNTIME_DIR, because the shell of a program
// can lack that variable while the session of SSH has it.
func RuntimeDir(system string, uid int) string {
	if system != osLinux {
		return ""
	}
	return filepath.Join("/run/user", strconv.Itoa(uid))
}

// RunDirs are the folders for what lives only as long as a sign-in, in the order in
// which they are used. The folder of systemd can come and go between the hook and the
// fetch, so whoever looks for an address looks in both.
func RunDirs(home, runtimeDir string) []string {
	var dirs []string
	if filepath.IsAbs(runtimeDir) && platform.CheckPrivateDir(runtimeDir) == nil {
		dirs = append(dirs, runtimeDir)
	}
	dirs = append(dirs, filepath.Join(home, ".local", "state", "agent-workstation-kit", "run"))
	for i, dir := range dirs {
		dirs[i] = filepath.Join(dir, "agent-workstation-kit", "tunnel")
	}
	return dirs
}
