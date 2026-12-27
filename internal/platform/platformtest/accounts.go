package platformtest

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	fakeFileMode   fs.FileMode = 0o644
	fakeFolderMode fs.FileMode = 0o755
	firstFakeGID               = 990

	fakeAdmin     = "admin"
	fakeDscl      = "/usr/bin/dscl"
	fakeBash      = "/bin/bash"
	fakeZsh       = "/bin/zsh"
	fakeLinger    = "/var/lib/systemd/linger/"
	fakeTemplates = "/Library/User Template/Non_localized" //nolint:misspell // the name on a Mac

	attrUID   = "UniqueID"
	attrGID   = "PrimaryGroupID"
	attrHome  = "NFSHomeDirectory"
	attrShell = "UserShell"

	attrSignIn = "AuthenticationAuthority"
	// hasPassword is its value for an account with a password.
	hasPassword = ";ShadowHash;"
	// attrIdentity is another one for each account that a Mac makes.
	attrIdentity = "GeneratedUID"

	dsclDelete = "-delete"
)

// AccountTools is a made-up machine with local accounts below a folder of the
// test. It answers the commands that the accounts provider runs on Ubuntu or on a
// Mac. The homes are real folders below Root, and on Ubuntu so are /etc/passwd
// and /etc/group.
type AccountTools struct {
	// Root is the folder of the made-up machine.
	Root string
	// Mac answers as a Mac does; otherwise the machine is an Ubuntu.
	Mac bool

	mu     sync.Mutex
	users  []fakeUser
	groups []fakeGroup
	inUse  []string
	kept   []string
	calls  []string
	fails  string
	breaks string
	loses  bool
	hides  bool
	// refuses is a Mac that lets nobody delete an account.
	refuses bool
	// inside are the groups that a group of a Mac holds. unclear is a Mac that does not
	// say who is in a group.
	inside  map[string][]string
	unclear bool
	owners  map[string]int
	// access are the entries of the access list of a folder on a Mac, as ls -led shows them.
	// hidden is a Mac that does not show the access lists.
	access map[string][]string
	hidden bool
	// made counts the accounts that a Mac made. mount is the folder of another disk.
	made  int
	mount string
	// passwords are the accounts of an Ubuntu with a password.
	passwords map[string]bool
	// taker is the beginning of the command at which another administrator makes an account
	// with the same name, directly after it with takeAfter.
	taker     string
	takeAfter bool
	// next is the answer to the next creation in one step, or nil for that of macOS.
	next *OneStepAnswer
}

// OneStepAnswer is how a made-up Mac answers the next creation of an account in one step.
type OneStepAnswer struct {
	Status int
	Words  string
	// Makes makes the record with the values of the call. OtherID gives it another GeneratedUID.
	Makes, OtherID bool
}

const (
	fakeOsascript   = "/usr/bin/osascript"
	fakeGpasswd     = "/usr/bin/gpasswd" //nolint:gosec // the name of a tool, no secret
	fakeDseditgroup = "/usr/sbin/dseditgroup"
)

type fakeUser struct {
	name  string
	attrs map[string]string
}

type fakeGroup struct {
	name, gid string
	members   []string
}

var _ platform.CommandRunner = (*AccountTools)(nil)

// NewAccountTools makes a machine with the accounts root and admin. admin is in
// the group of the administrators, sudo or admin, and has a home with a file.
func NewAccountTools(root string, mac bool) (*AccountTools, error) {
	m := &AccountTools{Root: root, Mac: mac}
	adminGroup, adminID, template := "sudo", "1000", "/etc/skel/.profile"
	const root0, shell = "root", "a shell\n"
	m.groups = []fakeGroup{{name: root0, gid: "0"}, {name: adminGroup, gid: "27", members: []string{fakeAdmin}}, {name: fakeAdmin, gid: adminID}}
	if mac {
		adminGroup, adminID, template = fakeAdmin, "501", fakeTemplates+"/Library/lab.plist"
		m.groups = []fakeGroup{{name: "wheel", gid: "0"}, {name: "staff", gid: "20"}, {name: adminGroup, gid: "80", members: []string{root0, fakeAdmin}}}
	}
	m.users = []fakeUser{m.user(root0, "0", "0", "/root"), m.user(fakeAdmin, adminID, map[bool]string{true: "20", false: adminID}[mac], m.home(fakeAdmin))}
	for path, text := range map[string]string{
		template: "from the system\n", m.home(fakeAdmin) + "/notes.txt": "mine\n", fakeBash: shell, fakeZsh: shell,
	} {
		if err := m.write(path, text); err != nil {
			return nil, err
		}
	}
	if mac {
		if err := errors.Join(m.writeBinary(fakeTemplates+"/"+macSettings, macOriginData), m.write(macEnglish+"/"+macSettings, macEnglishData)); err != nil {
			return nil, err
		}
	}
	return m, m.save()
}

func (m *AccountTools) home(name string) string {
	if m.Mac {
		return "/Users/" + name
	}
	return "/home/" + name
}

func (*AccountTools) user(name, uid, gid, home string) fakeUser {
	return fakeUser{name: name, attrs: map[string]string{
		attrUID: uid, attrGID: gid, attrHome: home, attrShell: fakeBash,
	}}
}

// The settings files that createhomedir of macOS 26.5.2 put into each new home, and the two
// kinds of templates that it made the first one from. They are the exact bytes, seen on
// 25 December 2026. The template of a language is a text with only the first of the keys.
const (
	macSettings     = "Library/Preferences/.GlobalPreferences.plist"
	macRegionNote   = "Library/Preferences/.GlobalPreferences_m.plist"
	macEnglish      = "/Library/User Template/English.lproj"
	macSettingsData = "YnBsaXN0MDDTAQIDBAUGXxAdQXBwbGVNaW5pYXR1cml6ZU9uRG91YmxlQ2xpY2tfEBpBcHBsZUFudGlBbGlhc2luZ1RocmVzaG9sZFtBcHBsZUxvY2FsZQgQBFVlbl9VUwgPL0xYWVsAAAAAAAABAQAAAAAAAAAHAAAAAAAAAAAAAAAAAAAAYQ=="
	macNoteData     = "YnBsaXN0MDDSAQIDBFtBcHBsZUxvY2FsZV8QD1NpZ19BcHBsZUxvY2FsZVVlbl9VU18QL0RpcmVjdG9yeVRvb2xzKDI1NzEpOiAyMDI2LTEyLTI1IDA5OjA0OjE3IChFU1QpCA0ZKzEAAAAAAAABAQAAAAAAAAAFAAAAAAAAAAAAAAAAAAAAYw=="
	macOriginData   = "YnBsaXN0MDDRAQJfEB1BcHBsZU1pbmlhdHVyaXplT25Eb3VibGVDbGljawgICysAAAAAAAABAQAAAAAAAAADAAAAAAAAAAAAAAAAAAAALA=="
	macEnglishData  = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>AppleAntiAliasingThreshold</key>
	<integer>4</integer>
</dict>
</plist>
`
)

func (m *AccountTools) writeBinary(path, base64Data string) error {
	data, err := base64.StdEncoding.DecodeString(base64Data)
	if err != nil {
		return fmt.Errorf("made-up machine: %w", err)
	}
	return m.write(path, string(data))
}

// Host reads this machine.
func (m *AccountTools) Host() platform.HostReader {
	return platform.HostReader{Root: m.Root, Runner: m, CheckTool: func(string) error { return nil }, Owner: m.Owner, Device: m.Device}
}

// SetHome gives the account name another home folder, as a person can. It makes none.
func (m *AccountTools) SetHome(name, home string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.findUser(name)
	if i < 0 {
		return fmt.Errorf("made-up machine: no account %s", name)
	}
	m.users[i].attrs[attrHome] = home
	return m.save()
}

// Connect connects another disk at path.
func (m *AccountTools) Connect(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mount = path
}

// Device is the number of the disk that path is on.
func (m *AccountTools) Device(path string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mount != "" && (path == m.mount || strings.HasPrefix(path, m.mount+"/")) {
		return 2
	}
	return 1
}

// Owner is the number of the account that has path as its home, or 0 for the system.
func (m *AccountTools) Owner(path string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if uid, ok := m.owners[path]; ok {
		return uid
	}
	for _, u := range m.users {
		if u.attrs[attrHome] == path {
			uid, _ := strconv.Atoi(u.attrs[attrUID])
			return uid
		}
	}
	return 0
}

// SetOwner gives the folder path to the account with the number uid.
func (m *AccountTools) SetOwner(path string, uid int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owners == nil {
		m.owners = map[string]int{}
	}
	m.owners[path] = uid
}

// SetInUse says which accounts have running programs.
func (m *AccountTools) SetInUse(names ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inUse = names
}

// SetKept says for which accounts macOS keeps a program of its own running, as macOS 26.5.2
// did for agent-01 while nobody was signed in.
func (m *AccountTools) SetKept(names ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kept = names
}

// SetPassword gives the account name a password, as a person can, or takes it away again.
func (m *AccountTools) SetPassword(name string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i := m.findUser(name); m.Mac && i >= 0 {
		m.users[i].attrs[attrSignIn] = map[bool]string{true: hasPassword, false: ";DisabledUser;"}[on]
	}
	if m.passwords == nil {
		m.passwords = map[string]bool{}
	}
	m.passwords[name] = on
}

// SetMainGroup makes group the main group of the account user. As on a real
// machine, the group does not list the account because of that.
func (m *AccountTools) SetMainGroup(user, group string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, g := m.findUser(user), m.findGroup(group)
	if u < 0 || g < 0 {
		return fmt.Errorf("'%s' or '%s' does not exist", user, group)
	}
	m.users[u].attrs[attrGID] = m.groups[g].gid
	return m.save()
}

// FailAt makes each command that begins with line fail. "" is none.
func (m *AccountTools) FailAt(line string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fails = line
}

// BreakAt makes each command that begins with line fail after it did its work. "" is
// none.
func (m *AccountTools) BreakAt(line string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.breaks = line
}

// TakeNameAt lets another administrator make an account with the name of the account in the
// next command that begins with line: a record of dscl, the creation in one step, the member
// of gpasswd or dseditgroup, or the account of createhomedir. It happens directly before that command, or directly after
// it with after. An account of that name is replaced by the one of the other administrator.
func (m *AccountTools) TakeNameAt(line string, after bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.taker, m.takeAfter = line, after
}

// AnswerOneStep sets the answer to the next creation of an account in one step.
func (m *AccountTools) AnswerOneStep(a OneStepAnswer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next = &a
}

// oneStep answers a creation in one step as macOS 26.5.2 did on 26 December 2026. It makes the
// record with all values and says "created". A name that is there, also a record that somebody
// only began, makes osascript crash with status 139, and nothing changes.
func (m *AccountTools) oneStep(argv []string) platform.ExecResult {
	answer := m.next
	m.next = nil
	name, pairs := argv[5], argv[6:]
	if answer == nil {
		answer = &OneStepAnswer{Words: "created\n", Makes: true}
		if m.findUser(name) >= 0 {
			answer = &OneStepAnswer{Status: 139}
		}
	}
	if answer.Makes && m.findUser(name) < 0 {
		attrs := map[string]string{}
		for i := 0; i+1 < len(pairs); i += 2 {
			attrs[pairs[i]] = pairs[i+1]
		}
		if answer.OtherID {
			attrs[attrIdentity] = "00000000-0000-4000-8000-000000000999"
		}
		if m.loses {
			delete(attrs, attrSignIn)
		}
		m.users = append(m.users, fakeUser{name: name, attrs: attrs})
	}
	return platform.ExecResult{ExitCode: answer.Status, Stdout: answer.Words}
}

// takeName makes the account of the other administrator, with the number 777.
func (m *AccountTools) takeName(argv []string) {
	m.taker = ""
	switch {
	case argv[0] == fakeOsascript:
		argv = []string{"/Users/" + argv[5]}
	case argv[0] == fakeGpasswd && len(argv) == 4:
		argv = []string{"/Users/" + argv[2]}
	case argv[0] == fakeDseditgroup && len(argv) == 10:
		argv = []string{"/Users/" + argv[6]}
	case argv[0] == "/usr/sbin/createhomedir":
		argv = []string{"/Users/" + argv[len(argv)-1]}
	}
	defer func() { _ = m.save() }()
	for _, arg := range argv {
		name, found := strings.CutPrefix(arg, "/Users/")
		if !found {
			continue
		}
		u := m.user(name, "777", "20", m.home(name))
		u.attrs[attrIdentity] = "00000000-0000-4000-8000-000000000777"
		if i := m.findUser(name); i >= 0 {
			m.users[i] = u
		} else {
			m.users = append(m.users, u)
		}
	}
}

// LoseMarks makes a Mac take each kind of sign-in with status 0 and keep none.
func (m *AccountTools) LoseMarks() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loses = true
}

// HideMarks makes a Mac answer about the sign-in as macOS 26.5.2 answers everybody who
// is not an administrator: "No such key", with status 0.
func (m *AccountTools) HideMarks(hide bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hides = hide
}

// RefuseDeletes makes a Mac answer the deletion of an account as macOS 26.5.2 answers an
// administrator over SSH without full disk access.
func (m *AccountTools) RefuseDeletes(refuse bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refuses = refuse
}

// Changes are the commands so far that change something.
func (m *AccountTools) Changes() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls)
}

// State is every account and group as text, for a comparison. It leaves out what a Mac
// gives to each new account anew.
func (m *AccountTools) State() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	for _, u := range m.users {
		attrs := maps.Clone(u.attrs)
		delete(attrs, attrIdentity)
		b.WriteString("user " + u.name + " " + fmt.Sprint(attrs) + "\n")
	}
	for _, g := range m.groups {
		b.WriteString("group " + g.name + " " + g.gid + " " + strings.Join(g.members, ",") + "\n")
	}
	return b.String()
}

func (m *AccountTools) write(path, text string) error {
	name := filepath.Join(m.Root, path)
	if err := os.MkdirAll(filepath.Dir(name), fakeFolderMode); err != nil { //nolint:gosec // as on a real machine
		return fmt.Errorf("made-up machine: %w", err)
	}
	if err := os.WriteFile(name, []byte(text), fakeFileMode); err != nil { //nolint:gosec // as on a real machine
		return fmt.Errorf("made-up machine: %w", err)
	}
	return nil
}

// save writes the two files that Ubuntu keeps its accounts in.
func (m *AccountTools) save() error {
	if m.Mac {
		return nil
	}
	var users, groups strings.Builder
	for _, u := range m.users {
		users.WriteString(strings.Join([]string{u.name, "x", u.attrs[attrUID], u.attrs[attrGID], "", u.attrs[attrHome], u.attrs[attrShell]}, ":") + "\n")
	}
	for _, g := range m.groups {
		groups.WriteString(strings.Join([]string{g.name, "x", g.gid, strings.Join(g.members, ",")}, ":") + "\n")
	}
	return errors.Join(m.write("/etc/passwd", users.String()), m.write("/etc/group", groups.String()))
}

// Run answers a command.
func (m *AccountTools) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return platform.ExecResult{}, fmt.Errorf("made-up machine: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(spec.Argv) == 0 {
		return platform.ExecResult{}, platform.ErrCommandEmpty
	}
	line := strings.Join(spec.Argv, " ")
	if m.taker != "" && !m.takeAfter && strings.HasPrefix(line, m.taker) {
		m.takeName(spec.Argv)
	}
	if m.fails != "" && strings.HasPrefix(line, m.fails) {
		return platform.ExecResult{ExitCode: 1, Stderr: "it failed\n"}, nil
	}
	if spec.Argv[0] == fakeOsascript && len(spec.Argv) > 6 {
		m.calls = append(m.calls, line)
		return m.oneStep(spec.Argv), nil
	}
	if m.refuses && strings.HasPrefix(line, fakeDscl+" . -delete /Users/") {
		return platform.ExecResult{ExitCode: 40, Stderr: "<main> delete status: eDSPermissionError\n<dscl_cmd> DS Error: -14120 (eDSPermissionError)\n"}, nil
	}
	if len(spec.Argv) == 8 && strings.HasPrefix(line, "/usr/sbin/dseditgroup -o checkmember -m ") {
		return m.checkMember(spec.Argv[7], spec.Argv[4]), nil
	}
	if out, ok := m.answer(spec.Argv); ok {
		return platform.ExecResult{Stdout: out}, nil
	}
	m.calls = append(m.calls, line)
	if err := errors.Join(m.change(spec.Argv), m.save()); err != nil {
		return platform.ExecResult{ExitCode: 1, Stderr: err.Error() + "\n"}, nil //nolint:nilerr // a tool says it with its status
	}
	if m.taker != "" && m.takeAfter && strings.HasPrefix(line, m.taker) {
		m.takeName(spec.Argv)
	}
	if m.breaks != "" && strings.HasPrefix(line, m.breaks) {
		return platform.ExecResult{ExitCode: 1, Stderr: "it broke\n"}, nil
	}
	return platform.ExecResult{}, nil
}

// checkMember answers as dseditgroup of macOS 26.5.2, also for a group inside of another.
func (m *AccountTools) checkMember(group, user string) platform.ExecResult {
	if m.unclear {
		return platform.ExecResult{ExitCode: 1}
	}
	i := m.findUser(user)
	for _, name := range append([]string{group}, m.inside[group]...) {
		g := m.findGroup(name)
		if g >= 0 && i >= 0 && (slices.Contains(m.groups[g].members, user) || m.groups[g].gid == m.users[i].attrs[attrGID]) {
			return platform.ExecResult{Stdout: "yes " + user + " is a member of " + group + "\n"}
		}
	}
	return platform.ExecResult{ExitCode: 67, Stdout: "no " + user + " is NOT a member of " + group + "\n"}
}

// PutInside puts the group inner of a Mac into the group outer.
func (m *AccountTools) PutInside(outer, inner string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inside == nil {
		m.inside = map[string][]string{}
	}
	m.inside[outer] = append(m.inside[outer], inner)
}

// SetNumber gives the login name the number uid, as an administrator can by hand, also a number
// that another login has.
func (m *AccountTools) SetNumber(name string, uid int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.findUser(name)
	if i < 0 {
		return fmt.Errorf("no login %s", name)
	}
	m.users[i].attrs[attrUID] = strconv.Itoa(uid)
	return m.save()
}

// ListWithoutLogin writes the name into the list of the group, as a deleted login leaves it.
func (m *AccountTools) ListWithoutLogin(group, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g := m.findGroup(group)
	if g < 0 {
		return fmt.Errorf("no group %s", group)
	}
	m.groups[g].members = append(m.groups[g].members, name)
	return m.save()
}

// SetAccess gives the folder path of a Mac the entries of an access list, each as ls -led
// shows it, such as "group:everyone deny delete".
func (m *AccountTools) SetAccess(path string, entries ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.access == nil {
		m.access = map[string][]string{}
	}
	m.access[path] = entries
}

// HideAccess makes a Mac show no access list.
func (m *AccountTools) HideAccess() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hidden = true
}

// BlurGroups makes a Mac give no clear answer about who is in a group.
func (m *AccountTools) BlurGroups() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unclear = true
}

// answer is for the commands that only read.
func (m *AccountTools) answer(argv []string) (string, bool) {
	var b strings.Builder
	switch {
	case argv[0] == "/bin/ps":
		// With "comm=" the real tool also names the program. Those here are sessions.
		root, session := "", ""
		if argv[len(argv)-1] == "comm=" {
			root, session = " systemd", " tmux: server"
		}
		b.WriteString("    0" + root + "\n")
		for _, name := range m.inUse {
			if i := m.findUser(name); i >= 0 {
				b.WriteString("  " + m.users[i].attrs[attrUID] + session + "\n")
			}
		}
		for _, name := range m.kept {
			if i := m.findUser(name); i >= 0 {
				b.WriteString("  " + m.users[i].attrs[attrUID] + " /usr/sbin/distnoted\n")
			}
		}
		return b.String(), true
	case argv[0] == "/bin/ls" && len(argv) == 3 && argv[1] == "-led":
		// As ls of macOS 26: the folder, then one line for each entry of its access list.
		if m.hidden {
			return "", true // nothing that wskit can read
		}
		mark := ""
		if len(m.access[argv[2]]) > 0 {
			mark = "+"
		}
		b.WriteString("drwx------" + mark + "  4 nobody  staff  128 Dec 26 02:00 " + argv[2] + "\n")
		for i, entry := range m.access[argv[2]] {
			b.WriteString(" " + strconv.Itoa(i) + ": " + entry + "\n")
		}
		return b.String(), true
	case argv[0] == "/usr/bin/passwd" && len(argv) == 3 && argv[1] == "--status" && m.findUser(argv[2]) >= 0:
		status := "L"
		if m.passwords[argv[2]] {
			status = "P"
		}
		return argv[2] + " " + status + " 2026-12-25 0 99999 7 -1\n", true
	case argv[0] == fakeDscl && len(argv) == 5 && argv[2] == "-read":
		i := m.findUser(strings.TrimPrefix(argv[3], "/Users/"))
		if i < 0 {
			return "", false // change says that it does not know this
		}
		if v := m.users[i].attrs[argv[4]]; v != "" && (argv[4] != attrSignIn || !m.hides) {
			return argv[4] + ": " + v + "\n", true
		}
		return "No such key: " + argv[4] + "\n", true
	case argv[0] != fakeDscl || len(argv) < 4 || argv[2] != "-list":
		return "", false
	}
	attribute := ""
	if len(argv) > 4 {
		attribute = argv[4]
	}
	if argv[3] == "/Users" {
		for _, u := range m.users {
			if attribute == "" {
				b.WriteString(u.name + "\n")
			} else if v := u.attrs[attribute]; v != "" {
				b.WriteString(fmt.Sprintf("%-24s ", u.name) + v + "\n")
			}
		}
		return b.String(), true
	}
	for _, g := range m.groups {
		if v := map[string]string{attrGID: g.gid, "GroupMembership": strings.Join(g.members, " ")}[attribute]; v != "" {
			b.WriteString(fmt.Sprintf("%-24s ", g.name) + v + "\n")
		}
	}
	return b.String(), true
}

func (m *AccountTools) findUser(name string) int {
	return slices.IndexFunc(m.users, func(u fakeUser) bool { return u.name == name })
}

func (m *AccountTools) findGroup(name string) int {
	return slices.IndexFunc(m.groups, func(g fakeGroup) bool { return g.name == name })
}

// change does what the real tool does, with the exact arguments that the provider
// uses. Anything else is an error, so a test sees a changed command.
func (m *AccountTools) change(argv []string) error {
	name := argv[len(argv)-1]
	switch strings.Join(argv[:len(argv)-1], " ") {
	case "/usr/sbin/userdel":
		return m.removeUser(name)
	case "/usr/sbin/groupadd --system", "/usr/sbin/dseditgroup -o create -q -n .":
		return m.addGroup(name, m.nextID(firstFakeGID))
	case "/usr/sbin/groupdel", "/usr/sbin/dseditgroup -o delete -q -n .":
		return m.removeGroup(name)
	case "/usr/bin/loginctl enable-linger":
		if m.findUser(name) < 0 {
			return fmt.Errorf("failed to look up user %s", name)
		}
		return m.write(fakeLinger+name, "")
	case "/usr/bin/loginctl disable-linger":
		if err := os.Remove(filepath.Join(m.Root, fakeLinger, name)); err != nil {
			return fmt.Errorf("made-up machine: %w", err)
		}
		return nil
	case "/usr/sbin/createhomedir -c -u":
		return errors.Join(m.makeHome(name, fakeTemplates, fakeFolderMode),
			m.writeBinary(m.home(name)+"/"+macSettings, macSettingsData), m.writeBinary(m.home(name)+"/"+macRegionNote, macNoteData))
	}
	switch {
	case len(argv) == 9 && strings.Join(argv[:7], " ") == "/usr/sbin/useradd --create-home --key HOME_MODE=0700 --shell /bin/zsh --uid":
		return m.addUbuntuUser(name, argv[7])
	case argv[0] == fakeGpasswd && len(argv) == 4:
		return m.member(argv[3], argv[2], argv[1] == "--add")
	case argv[0] == fakeDseditgroup && len(argv) == 10 && argv[2] == "edit":
		return m.member(argv[9], argv[6], argv[5] == "-a")
	case argv[0] == fakeDscl && len(argv) >= 4 && strings.HasPrefix(argv[3], "/Users/"):
		return m.dscl(argv[2], strings.TrimPrefix(argv[3], "/Users/"), argv[4:])
	}
	return fmt.Errorf("the made-up machine does not know: %s", strings.Join(argv, " "))
}

func (m *AccountTools) nextID(from int) string {
	used := func(id string) bool {
		return slices.ContainsFunc(m.users, func(u fakeUser) bool { return u.attrs[attrUID] == id }) ||
			slices.ContainsFunc(m.groups, func(g fakeGroup) bool { return g.gid == id })
	}
	for used(strconv.Itoa(from)) {
		from++
	}
	return strconv.Itoa(from)
}

func (m *AccountTools) addUbuntuUser(name, id string) error {
	if m.findUser(name) >= 0 {
		return fmt.Errorf("useradd: user '%s' already exists", name)
	}
	if slices.ContainsFunc(m.users, func(u fakeUser) bool { return u.attrs[attrUID] == id }) {
		return fmt.Errorf("useradd: UID %s is not unique", id)
	}
	number, err := strconv.Atoi(id)
	if err != nil {
		return fmt.Errorf("useradd: invalid user ID '%s'", id)
	}
	gid := m.nextID(number)
	u := m.user(name, id, gid, m.home(name))
	u.attrs[attrShell] = fakeZsh
	m.users = append(m.users, u)
	return errors.Join(m.addGroup(name, gid), m.makeHome(name, "/etc/skel", 0o700))
}

func (m *AccountTools) makeHome(name, template string, mode fs.FileMode) error {
	home := filepath.Join(m.Root, m.home(name))
	if err := os.CopyFS(home, os.DirFS(filepath.Join(m.Root, template))); err != nil {
		return fmt.Errorf("made-up machine: %w", err)
	}
	if err := os.Chmod(home, mode); err != nil {
		return fmt.Errorf("made-up machine: %w", err)
	}
	return nil
}

func (m *AccountTools) removeUser(name string) error {
	i := m.findUser(name)
	if i < 0 {
		return fmt.Errorf("user '%s' does not exist", name)
	}
	m.users = slices.Delete(m.users, i, i+1)
	if m.Mac {
		return nil // the names stay in the groups
	}
	for i := range m.groups {
		m.groups[i].members = slices.DeleteFunc(m.groups[i].members, func(u string) bool { return u == name })
	}
	if own := m.findGroup(name); own >= 0 && len(m.groups[own].members) == 0 {
		m.groups = slices.Delete(m.groups, own, own+1)
	}
	return nil
}

func (m *AccountTools) addGroup(name, gid string) error {
	if m.findGroup(name) >= 0 {
		return fmt.Errorf("group '%s' already exists", name)
	}
	m.groups = append(m.groups, fakeGroup{name: name, gid: gid})
	return nil
}

func (m *AccountTools) removeGroup(name string) error {
	i := m.findGroup(name)
	if i < 0 {
		return fmt.Errorf("group '%s' does not exist", name)
	}
	m.groups = slices.Delete(m.groups, i, i+1)
	return nil
}

func (m *AccountTools) member(group, user string, add bool) error {
	i := m.findGroup(group)
	if i < 0 || m.findUser(user) < 0 {
		return fmt.Errorf("'%s' or '%s' does not exist", group, user)
	}
	members := slices.DeleteFunc(slices.Clone(m.groups[i].members), func(u string) bool { return u == user })
	if add {
		members = append(members, user)
	}
	m.groups[i].members = members
	return nil
}

func (m *AccountTools) dscl(verb, name string, attribute []string) error {
	i := m.findUser(name)
	switch {
	case verb == dsclDelete && len(attribute) == 0:
		return m.removeUser(name)
	case verb == dsclDelete && len(attribute) == 1 && i >= 0:
		delete(m.users[i].attrs, attribute[0])
		return nil
	case verb == "-passwd" && len(attribute) == 0 && i >= 0:
		// As macOS 26.5.2 answered on 25 December 2026.
		if strings.Contains(m.users[i].attrs[attrSignIn], ";DisabledUser;") {
			return errors.New("<dscl_cmd> DS Error: -14167 (eDSAuthAccountDisabled)\npasswd: DS error: eDSAuthAccountDisabled")
		}
		m.users[i].attrs[attrSignIn] = hasPassword
		return nil
	case verb != "-create" || (len(attribute) != 0 && len(attribute) != 2):
		return fmt.Errorf("the made-up machine does not know: dscl %s %s %q", verb, name, attribute)
	case i < 0 && len(attribute) == 0:
		m.made++
		m.users = append(m.users, fakeUser{name: name, attrs: map[string]string{attrIdentity: fmt.Sprintf("00000000-0000-4000-8000-%012d", m.made)}})
		return nil
	case i < 0:
		// dscl -create also makes the record when it sets a value, as on macOS.
		m.made++
		m.users = append(m.users, fakeUser{name: name, attrs: map[string]string{
			attrIdentity: fmt.Sprintf("00000000-0000-4000-8000-%012d", m.made), attribute[0]: attribute[1],
		}})
	case len(attribute) == 2:
		m.users[i].attrs[attribute[0]] = attribute[1]
		if m.loses {
			delete(m.users[i].attrs, attrSignIn)
		}
	}
	return nil
}
