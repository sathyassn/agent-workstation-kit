package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// RecordFilename is the file, in the state folder of the kit, with the choice of the
// last apply. A command without --config reads it there.
const RecordFilename = "mcp.toml"

// Checks that Verify reports.
const (
	CheckChoice     contract.CheckName = "mcp-choice"
	CheckServers    contract.CheckName = "mcp-servers"
	CheckConnectors contract.CheckName = "mcp-connectors"
	CheckLastApply  contract.CheckName = "mcp-last-apply"
	CheckTurnedOff  contract.CheckName = "mcp-turned-off"
	CheckSignIn     contract.CheckName = "mcp-sign-in"
)

const (
	planPrefix    = "mcp-"
	planDigestLen = 16
	detailOK      = "ok"
	byChoice      = "as you chose"
)

// LoginState says what the kit knows about who uses this login.
type LoginState int

// Known states of the stored login answer.
const (
	LoginUnknown LoginState = iota
	LoginPerson
	LoginAgents
)

// Options say which account the unit serves.
type Options struct {
	// Home is the home folder, and StateDir the state folder of the kit.
	Home, StateDir string
	Catalog        *Catalog
	Replace        Replace
	// LoginStatus returns who uses this login and any read problem when unknown.
	LoginStatus func(ctx context.Context) (LoginState, string)
	Getenv      func(string) string
}

// Unit gives every agent program of one account the same MCP servers.
type Unit struct {
	o        Options
	record   string
	settings *Settings

	mu    sync.Mutex
	plans map[contract.PlanID]*plan
	keys  map[contract.StateKey]bool // every setting that a plan names
	last  *contract.Receipt
	// stayed are the files that an undo left; see SetLast.
	stayed []string
}

var _ contract.Unit = (*Unit)(nil)

// New returns the unit for one account. It reads nothing yet.
func New(o Options) (*Unit, error) {
	for _, dir := range []string{o.Home, o.StateDir} {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" {
			return nil, fmt.Errorf("%w: the home folder and the state folder must be absolute paths", ErrInvalidConfig)
		}
	}
	if o.Catalog == nil || o.Replace == nil {
		return nil, fmt.Errorf("%w: the list of servers or the way to write a file is missing", ErrInvalidConfig)
	}
	return &Unit{
		o: o, record: filepath.Join(o.StateDir, RecordFilename), settings: NewSettings(o.Catalog, o.Replace),
		plans: map[contract.PlanID]*plan{}, keys: map[contract.StateKey]bool{},
	}, nil
}

// ID returns contract.UnitMCP.
func (*Unit) ID() contract.UnitID { return contract.UnitMCP }

// Provider returns the provider that the engine has to know for an apply.
func (u *Unit) Provider() *Settings { return u.settings }

// SetLast tells the unit what the last apply in the journal of the kit left, or nil
// when the journal knows of none. stayed are the files that an undo left, because
// somebody had changed them after the kit wrote them.
func (u *Unit) SetLast(last *contract.Receipt, stayed []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.last, u.stayed = last, slices.Clone(stayed)
}

// left returns what the last apply left at target. It is empty when no run of the
// journal wrote it, or when the last run took it away.
func (u *Unit) left(target string) contract.Digest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return leftBy(u.last, target)
}

func leftBy(last *contract.Receipt, target string) contract.Digest {
	if last == nil {
		return ""
	}
	for _, ch := range last.Changes {
		if ch.Target == target && ch.After != digestOf(valueNone) {
			return ch.After
		}
	}
	return ""
}

func digestOf(text string) contract.Digest {
	sum := sha256.Sum256([]byte(text))
	return contract.Digest(hex.EncodeToString(sum[:]))
}

// Describe declares the record and the settings of every plan so far.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeUser,
		DependsOn:      []contract.UnitID{contract.UnitAgentSettings},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.record},
		OwnedStateKeys: slices.Sorted(maps.Keys(u.keys)),
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// step is one setting with its value at the time of the plan and the one that it
// must have.
type step struct {
	place     place
	now, want string
}

type plan struct {
	choice           choice
	before           string // the value of the record, or empty
	want             string
	steps            []step
	notes            []string
	signIns          []string
	chosen           []contract.ConfigKey
	blocked          []string
	connectorBlocked []string
}

func (b *plan) block(format string, args ...any) {
	b.blocked = append(b.blocked, fmt.Sprintf(format, args...))
}

func (b *plan) note(format string, args ...any) {
	b.notes = append(b.notes, fmt.Sprintf(format, args...))
}

func (u *Unit) build(ctx context.Context, in contract.Inputs) (*plan, error) {
	b := &plan{}
	data, value, err := readFile(u.record)
	if err != nil {
		return nil, err
	}
	b.before = string(data)
	switch known := u.left(u.record) != ""; {
	case isOther(value):
		b.block("%s is a link or not a regular file; review it by hand", u.record)
		return b, nil
	case value == valueNone || known:
	case slices.Contains(u.stayed, u.record):
		b.block("an earlier undo left %s, because it was changed after wskit wrote it. So wskit does not replace it. Move it away, keep what you need from it, and start again", u.record)
		return b, nil
	default:
		b.block("%s exists and wskit did not write it, so wskit does not replace it. Move it away first, and keep what you need from it", u.record)
		return b, nil
	}
	last, err := readChoice(u.record, data)
	if err != nil {
		b.block("%v", err)
		return b, nil
	}
	if b.choice, err = chooseFrom(u.o.Catalog, last, in.Config); err != nil {
		b.block("%v", err)
		return b, nil
	}
	for _, key := range Keys() {
		if _, ok := in.Config[key]; ok {
			b.chosen = append(b.chosen, key)
		}
	}
	b.want = string(b.choice.render())
	found := false
	for _, p := range programs() {
		there, err := u.addProgram(ctx, b, p)
		if err != nil {
			return nil, err
		}
		found = found || there
	}
	if !found {
		b.note("wskit found no agent program that is set up in this account.")
	}
	return b, nil
}

// at returns the value of a place now. A damaged file blocks the plan: then ok is
// false. The message never says what stands in the file.
func (u *Unit) at(ctx context.Context, b *plan, p place) (value string, ok bool, err error) {
	value, err = u.settings.look(ctx, p.key())
	if errors.Is(err, ErrBroken) || errors.Is(err, os.ErrPermission) {
		reason := strings.TrimPrefix(err.Error(), p.path+": ")
		if errors.Is(err, os.ErrPermission) {
			reason = "this account cannot read it"
		}
		text := "wskit changes nothing, because " + p.path + " cannot be used: " + strings.TrimPrefix(reason, ErrBroken.Error()+": ") + ". Repair it and start again"
		if !slices.Contains(b.blocked, text) {
			b.block("%s", text)
		}
		return "", false, nil
	}
	return value, err == nil, err
}

// addProgram plans the settings of one program. there is false when the program is
// not set up in this account.
func (u *Unit) addProgram(ctx context.Context, b *plan, p program) (there bool, err error) {
	folder := place{kind: placeFolder, path: filepath.Join(u.o.Home, p.folder)}
	file := place{kind: placeFile, path: filepath.Join(u.o.Home, p.file)}
	state, ok, err := u.at(ctx, b, folder)
	if err != nil || !ok {
		return ok, err
	}
	hasFile, _, err := u.at(ctx, b, file)
	if err != nil {
		return false, err
	}
	if state == valueNone && (hasFile == valueNone || p.ownFolder != "") {
		if len(b.choice.Servers) > 0 {
			b.note("%s has no folder %s here, so it gets no servers. Start it once, or run `wskit agent-settings apply`, and then run this command again.", p.name, folder.path)
		}
		return false, nil
	}
	if state != folderValue && state != valueNone {
		if p.connectors != "" {
			if off, keepUnknown, _, _ := u.connectorsWant(ctx, b, filepath.Join(u.o.Home, p.connectors)); off || keepUnknown {
				msg := fmt.Sprintf("%s is a link or not a folder, so wskit leaves %s alone and the connectors of the claude.ai account cannot be turned off. Replace %s with a regular folder, or set allow_chat_connectors = true under [mcp]", folder.path, p.name, folder.path)
				b.block("%s", msg)
				b.connectorBlocked = append(b.connectorBlocked, msg)
				return true, nil
			}
		}
		b.note("%s is a link or not a folder, so wskit leaves %s alone.", folder.path, p.name)
		return true, nil
	}
	if other := u.otherHome(p); other != "" {
		b.note("%s names %s as the folder of %s in this terminal. wskit changes only the one in the home folder.", p.homeEnv, other, p.name)
	}
	if err := u.addServers(ctx, b, p, file, hasFile); err != nil {
		return true, err
	}
	if p.connectors == "" {
		return true, nil
	}
	if state == valueNone {
		if off, keepUnknown, _, _ := u.connectorsWant(ctx, b, filepath.Join(u.o.Home, p.connectors)); off || keepUnknown {
			msg := fmt.Sprintf("%s is missing, so the connectors of the claude.ai account cannot be turned off. Create %s, or set allow_chat_connectors = true under [mcp]", folder.path, folder.path)
			b.block("%s", msg)
			b.connectorBlocked = append(b.connectorBlocked, msg)
		}
		return true, nil
	}
	return true, u.addConnectors(ctx, b, filepath.Join(u.o.Home, p.connectors))
}

// folderValue is the value of a folder that is there.
const folderValue = "folder"

func (u *Unit) otherHome(p program) string {
	if u.o.Getenv == nil || p.homeEnv == "" {
		return ""
	}
	dir := u.o.Getenv(p.homeEnv)
	if dir == "" || filepath.Clean(dir) == filepath.Join(u.o.Home, p.folder) {
		return ""
	}
	return dir
}

func (u *Unit) addServers(ctx context.Context, b *plan, p program, file place, hasFile string) error {
	needed := len(b.choice.Servers) > 0 || slices.ContainsFunc(u.o.Catalog.Names(), func(id string) bool {
		return u.left(label(place{kind: placeServer, path: file.path, id: id}.key())) != ""
	})
	if !needed {
		return nil // so a damaged file of a program is nothing to stop for
	}
	if isOther(hasFile) {
		b.block("%s is a link, or not a regular file of this account, so wskit does not change it", file.path)
		return nil
	}
	if leftovers, err := findUnfinished(file.path); err != nil {
		return err
	} else if len(leftovers) > 0 {
		b.block("%s", unfinishedCopySentence(strings.Join(leftovers, ", "), file.path))
		return nil
	}
	var steps []step
	adds := false
	for _, id := range u.o.Catalog.Names() {
		server, _ := u.o.Catalog.Lookup(id)
		s := step{place: place{kind: placeServer, path: file.path, id: id}}
		now, ok, err := u.at(ctx, b, s.place)
		if err != nil || !ok {
			return err
		}
		wrote := u.left(label(s.place.key()))
		ours := now != valueNone && wrote == digestOf(now)
		s.now = now
		switch selected := slices.Contains(b.choice.Servers, id); {
		case selected:
			s.want = server.entry().value()
			if now != valueNone && now != s.want && !ours && wrote == "" {
				b.block("%s already has a server %s with other settings, and wskit did not write it. It stays. Take it out or give it another name there, or leave %s out", file.path, id, id)
				return nil
			}
			adds = adds || now == valueNone
			if server.RequiresSignIn {
				b.signIns = append(b.signIns, u.signIn(p, server))
			}
		case ours || (wrote != "" && now != valueNone): // an edited one stops the apply; see StatusWithReceipt
			keys, err := u.settings.extraKeys(ctx, s.place)
			if err != nil {
				return err
			}
			if len(keys) > 0 {
				b.block("%s: the server %s holds your own settings (%s), so wskit does not remove it. Remove those settings there first, or remove the server by hand", file.path, id, strings.Join(keys, ", "))
				continue
			}
		default:
			continue
		}
		steps = append(steps, s)
	}
	if adds {
		for _, above := range u.above(p, file) {
			now, ok, err := u.at(ctx, b, above)
			if err != nil || !ok {
				return err
			}
			want := valueThere
			if above.kind == placeFolder {
				want = folderValue
			}
			if now != valueNone && now != want {
				b.block("%s has a form that wskit does not know at %s, so wskit does not change it", above.path, above.key())
				return nil
			}
			if now == valueNone {
				b.steps = append(b.steps, step{place: above, want: want})
			}
		}
	}
	b.steps = append(b.steps, steps...)
	return nil
}

// above are the places that must be there before a server, the outer one first.
func (u *Unit) above(p program, file place) []place {
	var out []place
	if p.ownFolder != "" {
		out = append(out, place{kind: placeFolder, path: filepath.Join(u.o.Home, p.ownFolder)})
	}
	out = append(out, file)
	if groupOf(file.path) == jsonGroup {
		out = append(out, place{kind: placeGroup, path: file.path})
	}
	return out
}

func (u *Unit) signIn(p program, server Server) string {
	text := "Sign in to " + server.ID + " in " + p.name + ": " + strings.ReplaceAll(p.signIn, "NAME", server.ID) + "."
	if server.SignInNote != "" {
		text += " " + server.SignInNote
	}
	return text
}

func (u *Unit) connectorsWant(ctx context.Context, b *plan, path string) (off, keepUnknown bool, wrote contract.Digest, loginProblem string) {
	login := LoginUnknown
	if u.o.LoginStatus != nil {
		login, loginProblem = u.o.LoginStatus(ctx)
	}
	wrote = u.left(label(place{kind: placeConnectors, path: path}.key()))
	if allow := b.choice.AllowChatConnectors; allow != nil {
		off = !*allow
		return off, false, wrote, loginProblem
	}
	switch login {
	case LoginAgents:
		off = true
	case LoginPerson:
		off = false
	default:
		keepUnknown = wrote != ""
	}
	return off, keepUnknown, wrote, loginProblem
}

// addConnectors plans the switch that keeps Claude Code from loading the connectors
// of a claude.ai account.
func (u *Unit) addConnectors(ctx context.Context, b *plan, path string) error {
	s := step{place: place{kind: placeConnectors, path: path}}
	off, keepUnknown, wrote, loginProblem := u.connectorsWant(ctx, b, path)
	if !off && !keepUnknown && wrote == "" {
		if b.choice.AllowChatConnectors == nil {
			if loginProblem != "" {
				b.note("wskit could not read who uses this login (%s), so the connectors of the claude.ai account stay as they are. To turn them off here, set allow_chat_connectors = false under [mcp].", loginProblem)
			} else {
				b.note("The connectors of the claude.ai account stay as they are in Claude Code, because this login counts as the login of a person. To turn them off here, set allow_chat_connectors = false under [mcp].")
			}
		}
		return nil
	}
	file := place{kind: placeFile, path: path}
	hasFile, _, err := u.at(ctx, b, file)
	if err != nil {
		return err
	}
	if isOther(hasFile) {
		if off || keepUnknown {
			msg := fmt.Sprintf("%s is a link, or not a regular file of this account. So wskit leaves it alone, and the connectors of the claude.ai account cannot be turned off. Replace it with a regular file, or set allow_chat_connectors = true under [mcp]", path)
			b.block("%s", msg)
			b.connectorBlocked = append(b.connectorBlocked, msg)
			return nil
		}
		b.note("%s is a link, or not a regular file of this account. So wskit leaves it alone, and the connectors of the claude.ai account stay as they are.", path)
		return nil
	}
	if leftovers, err := findUnfinished(path); err != nil {
		return err
	} else if len(leftovers) > 0 {
		msg := unfinishedCopySentence(strings.Join(leftovers, ", "), path)
		b.block("%s", msg)
		if off || keepUnknown {
			b.connectorBlocked = append(b.connectorBlocked, msg)
		}
		return nil
	}
	now, ok, err := u.at(ctx, b, s.place)
	if err != nil || !ok {
		return err
	}
	s.now = now
	if keepUnknown {
		why := "no stored answer to who uses this login was found"
		if loginProblem != "" {
			why = loginProblem
		}
		if now == valueOn {
			s.want = valueOn
			b.steps = append(b.steps, s)
			b.note("wskit keeps the connectors of the claude.ai account off in Claude Code, because who uses this login is not known (%s). To turn them on again, answer `wskit agent-settings apply --login-used-by person --apply` or set allow_chat_connectors = true under [mcp].", why)
		} else {
			msg := fmt.Sprintf("%s: wskit previously turned off the connectors of the claude.ai account, who uses this login is not known (%s), and %s is no longer true. Answer `wskit agent-settings apply --login-used-by person --apply` or set allow_chat_connectors under [mcp]", path, why, connectorsOff)
			b.block("%s", msg)
			b.connectorBlocked = append(b.connectorBlocked, msg)
		}
		return nil
	}
	switch {
	case off && now == valueNone:
		if hasFile == valueNone {
			b.steps = append(b.steps, step{place: file, want: valueThere})
		}
		s.want = valueOn
		b.steps = append(b.steps, s)
		why := "because only agents use this login"
		if b.choice.AllowChatConnectors != nil {
			why = byChoice
		}
		b.note("Claude Code stops loading the connectors of the claude.ai account, %s.", why)
	case off && now == valueOn:
		s.want = valueOn
		b.steps = append(b.steps, s)
	case off:
		msg := fmt.Sprintf("%s already sets %s to something else. wskit did not write it, so it stays. Remove it there, or set allow_chat_connectors = true under [mcp]", path, connectorsOff)
		b.block("%s", msg)
		b.connectorBlocked = append(b.connectorBlocked, msg)
	case now != valueNone: // the kit wrote it, or the check for edits stops the apply
		b.steps = append(b.steps, s)
		why, more := "because this login counts as the login of a person now", " To keep them off, set allow_chat_connectors = false under [mcp]."
		if b.choice.AllowChatConnectors != nil {
			why, more = byChoice, ""
		}
		b.note("wskit had turned the connectors of the claude.ai account off in Claude Code. This change turns them on again, %s.%s", why, more)
	}
	return nil
}

func (s step) change() contract.Change {
	ch := contract.Change{Target: label(s.place.key()), Action: contract.ActionSet, Before: digestOf(s.now), After: digestOf(s.want), Risk: contract.RiskLow}
	switch {
	case s.now == s.want:
		ch.Action = contract.ActionNone
	case s.now == valueNone:
		ch.Action, ch.Before = contract.ActionCreate, ""
	case s.want == valueNone:
		ch.Action, ch.After = contract.ActionRemove, ""
	}
	return ch
}

func (u *Unit) recordChange(b *plan) contract.Change {
	ch := contract.Change{Target: u.record, Action: contract.ActionReplace, Before: digestOf(b.before), After: digestOf(b.want), Risk: contract.RiskLow}
	switch b.before {
	case b.want:
		ch.Action = contract.ActionNone
	case "":
		ch.Action, ch.Before = contract.ActionCreate, ""
	}
	return ch
}

// Plan previews the record and the settings of each program.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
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
		p.Changes = append(p.Changes, u.recordChange(b))
		for _, s := range b.steps {
			p.Changes = append(p.Changes, s.change())
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: encode the plan: %w", u.ID(), err)
	}
	p.Digest = digestOf(string(raw))
	p.ID = contract.PlanID(planPrefix + string(p.Digest)[:planDigestLen])
	u.mu.Lock()
	defer u.mu.Unlock()
	u.plans[p.ID] = b
	for _, s := range b.steps {
		u.keys[s.place.key()] = true
	}
	return p, nil
}

func (u *Unit) lookup(id contract.PlanID) (*plan, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.plans[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrPlanUnknown, id)
	}
	return b, nil
}

// Notes are the lines for the person who reads the preview.
func (u *Unit) Notes(_ context.Context, p contract.Plan) ([]string, error) {
	b, err := u.lookup(p.ID)
	if err != nil {
		return nil, err
	}
	notes := slices.Clone(b.notes)
	if len(b.choice.Servers) == 0 {
		notes = append(notes, "No server is chosen. The list has "+strings.Join(u.o.Catalog.Names(), ", ")+". Choose one with `wskit mcp add NAME`.")
	}
	for _, s := range b.signIns {
		notes = append(notes, "After the change, a person signs in once. "+s)
	}
	return notes, nil
}

// NextSteps is what a person does after the apply of p.
func (u *Unit) NextSteps(p contract.Plan) []string {
	b, err := u.lookup(p.ID)
	if err != nil {
		return nil
	}
	return slices.Clone(b.signIns)
}

// Apply writes the record, and then gives each setting its value.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if len(b.blocked) > 0 {
		return fmt.Errorf("apply %s: %w: %s", u.ID(), ErrPlanBlocked, strings.Join(b.blocked, "; "))
	}
	data, value, err := readFile(u.record)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if isOther(value) || string(data) != b.before {
		return fmt.Errorf("apply %s: %w: %s", u.ID(), ErrPlanDrifted, u.record)
	}
	for _, s := range b.steps {
		state, err := u.settings.Read(ctx, s.place.key())
		if err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		if state.Value != s.now {
			return fmt.Errorf("apply %s: %w: %s", u.ID(), ErrPlanDrifted, s.place.key())
		}
	}
	if u.recordChange(b).Action != contract.ActionNone {
		if err := tx.WriteFile(ctx, u.record, []byte(b.want), filePerm, contract.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), u.record, err)
		}
	}
	for _, s := range b.steps {
		if s.now == s.want {
			continue
		}
		if err := tx.SetState(ctx, u.settings, s.place.key(), contract.State{Value: s.want}); err != nil {
			return fmt.Errorf("apply %s: %s: %w", u.ID(), s.place.key(), err)
		}
	}
	for _, text := range b.signIns {
		tx.Emit(contract.Event{Unit: u.ID(), Kind: contract.EventHandover, Text: text})
	}
	return nil
}

// Verify checks the record and every setting that the plan names.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	return u.check(ctx, b)
}

func (u *Unit) check(ctx context.Context, b *plan) (contract.Result, error) {
	var record []string
	for _, msg := range b.blocked {
		if !slices.Contains(b.connectorBlocked, msg) {
			record = append(record, msg)
		}
	}
	if len(record) == 0 {
		data, value, err := readFile(u.record)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		switch {
		case value == valueNone:
			record = append(record, u.record+" is missing: nothing was applied here yet, or somebody removed it")
		case string(data) != b.want:
			record = append(record, u.record+" was changed, or names other servers")
		}
	}
	var servers []string
	connectors := slices.Clone(b.connectorBlocked)
	for _, s := range b.steps {
		now, err := u.settings.look(ctx, s.place.key())
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		if now == s.want {
			continue
		}
		text := s.place.path + ": "
		switch {
		case s.place.kind == placeConnectors && s.want == valueNone:
			connectors = append(connectors, text+"the connectors of the claude.ai account are still off")
		case s.place.kind == placeConnectors:
			connectors = append(connectors, text+"the connectors of the claude.ai account are not off")
		case s.place.kind != placeServer: // the server below it says more
		case now == valueNone:
			servers = append(servers, text+"the server "+s.place.id+" is missing")
		case s.want == valueNone:
			servers = append(servers, text+"the server "+s.place.id+" is still there, and nobody chose it")
		default:
			servers = append(servers, text+"the server "+s.place.id+" is not as this version of wskit writes it")
		}
	}
	res := contract.Result{Unit: u.ID(), Outcome: contract.OutcomeVerified}
	for _, c := range []struct {
		name   contract.CheckName
		issues []string
	}{{CheckChoice, record}, {CheckServers, servers}, {CheckConnectors, connectors}} {
		addCheck(&res, c.name, c.issues)
	}
	return res, nil
}

func addCheck(res *contract.Result, name contract.CheckName, issues []string) {
	detail := detailOK
	if len(issues) > 0 {
		detail, res.Outcome = strings.Join(issues, "; "), contract.OutcomeFailed
	}
	res.Checks = append(res.Checks, contract.CheckResult{Name: name, OK: len(issues) == 0, Detail: detail})
}

// VerifyLast is Verify, and it compares the record with the last apply in the
// journal too. It also names the sign-ins of a person, which wskit cannot see.
func (u *Unit) VerifyLast(ctx context.Context, p contract.Plan) (contract.Result, error) {
	res, err := u.Verify(ctx, p)
	if err != nil {
		return res, err
	}
	data, value, err := readFile(u.record)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	var problems []string
	switch after := u.left(u.record); {
	case after == "" && slices.Contains(u.stayed, u.record):
		problems = append(problems, "the servers cannot be confirmed, because an earlier undo left "+u.record+": it was changed after wskit wrote it")
	case after == "":
		problems = append(problems, "the servers cannot be confirmed, because the journal of wskit knows of no apply")
	case value != valueThere || digestOf(string(data)) != after:
		problems = append(problems, u.record+" is not as the last apply left it")
	}
	addCheck(&res, CheckLastApply, problems)
	b, err := u.lookup(p.ID)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		return res, nil //nolint:nilerr // the result already says what is wrong
	}
	var off []string
	for _, s := range b.steps {
		if s.place.kind == placeServer && s.want != valueNone && u.settings.turnedOff(s.place) {
			off = append(off, s.place.path+": the server "+s.place.id+" is turned off there, so the program does not load it. wskit leaves that as it is.")
		}
	}
	if len(off) > 0 {
		res.Checks = append(res.Checks, contract.CheckResult{Name: CheckTurnedOff, OK: true, Detail: strings.Join(off, " ")})
	}
	if len(b.signIns) > 0 {
		res.Checks = append(res.Checks, contract.CheckResult{
			Name: CheckSignIn, OK: true,
			Detail: "wskit cannot see whether somebody signed in. " + strings.Join(b.signIns, " "),
		})
	}
	return res, nil
}

// Revert is not how the changes go back; see ErrJournalUndo.
func (u *Unit) Revert(context.Context, contract.Tx, contract.Receipt) error {
	return fmt.Errorf("revert %s: %w", u.ID(), ErrJournalUndo)
}

// Status reports whether the settings of the last apply are there.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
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

// StatusWithReceipt counts only an edit as a difference: another record, or a server
// that somebody changed. One that is gone is no edit: the next apply writes it again.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	st, err := u.Status(ctx)
	if err != nil {
		return contract.Status{}, err
	}
	st.Drift = []string{}
	if last == nil {
		return st, nil
	}
	for _, ch := range last.Changes {
		if leftBy(last, ch.Target) == "" {
			continue
		}
		if ch.Target == u.record {
			data, _, err := readFile(u.record)
			if err != nil {
				return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
			}
			if digestOf(string(data)) != ch.After {
				st.Drift = append(st.Drift, u.record+" is not as wskit left it")
			}
			continue
		}
		key, ok := strings.CutPrefix(ch.Target, string(ProviderName)+":")
		p, err := parsePlace(contract.StateKey(key))
		if !ok || err != nil || (p.kind != placeServer && p.kind != placeConnectors) {
			continue
		}
		now, err := u.settings.look(ctx, p.key())
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		if now == valueNone || digestOf(now) == ch.After {
			continue
		}
		what := "the server " + p.id
		if p.kind == placeConnectors {
			what = connectorsOff
		}
		st.Drift = append(st.Drift, p.path+": "+what+" is not as wskit wrote it")
	}
	return st, nil
}
