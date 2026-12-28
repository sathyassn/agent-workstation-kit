package ssh

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
)

const (
	adminName = "admin"
	labName   = "lab"
	agentName = "agent-01"
	otherName = "First.Last"
)

// names are the accounts of the made-up machine, with their groups.
type names struct {
	accounts []string
	groups   map[string][]string
	// foreign says that the files belong to another account than the one that has them.
	foreign bool
	// inside are the groups that a group holds, as on a Mac.
	inside map[string][]string
	// unclear are the accounts that the system gives no clear answer for.
	unclear []string
	// main is the main group of an account, which the list of the group leaves out.
	main map[string]string
	// system are accounts of programs of Ubuntu: a low number and no login.
	system []string
}

func (n names) InGroup(_ context.Context, group, user string) (in, known bool, err error) {
	in = slices.Contains(n.groups[group], user) || n.main[user] == group ||
		slices.ContainsFunc(n.inside[group], func(inner string) bool { return slices.Contains(n.groups[inner], user) })
	known = !slices.Contains(n.unclear, user)
	return in && known, known, nil
}

func (n names) Names(context.Context) ([]string, error) { return n.accounts, nil }

func (n names) Account(_ context.Context, name string) (contract.AccountEntry, bool, error) {
	uid := os.Getuid()
	if n.foreign && name == adminName {
		uid++
	}
	entry := contract.AccountEntry{Name: name, UID: uid, Home: "/home/" + name, Shell: "/bin/bash"}
	if slices.Contains(n.system, name) {
		entry.UID, entry.Shell = 105, "/usr/sbin/nologin"
	}
	return entry, slices.Contains(n.accounts, name), nil
}

func (n names) Group(_ context.Context, name string) (contract.GroupEntry, bool, error) {
	members, found := n.groups[name]
	return contract.GroupEntry{Name: name, Members: members}, found, nil
}

func separate(config map[contract.ConfigKey]string) contract.Inputs {
	config[KeyRemoteAccess] = "on"
	return contract.Inputs{Config: config, Topology: contract.TopologySeparate}
}

func TestWhoComesIn(t *testing.T) {
	t.Parallel()
	const admin, people, agent = accounts.ConfigKeyAdmin, accounts.ConfigKeyPeople, accounts.ConfigKeyAgent
	type options = map[contract.ConfigKey]string
	for name, tc := range map[string]struct {
		in    contract.Inputs
		users string // with commas
		agent string
		says  string // of the refusal
	}{
		"from [accounts]":         {in: separate(options{admin: adminName, people: "lab,First.Last,lab", agent: agentName}), users: "First.Last,admin,lab", agent: agentName},
		"a list of its own":       {in: separate(options{admin: adminName, people: labName, agent: agentName, KeyAllowUsers: adminName}), users: adminName, agent: agentName},
		"the agents in the list":  {in: separate(options{admin: adminName, agent: agentName, KeyAllowUsers: "admin,agent-01"}), says: "the account of the agents"},
		"no name for the agents":  {in: separate(options{admin: adminName}), says: string(agent)},
		"one account for all":     {in: contract.Inputs{Topology: contract.TopologySingle, Config: options{admin: labName, people: labName, agent: labName, KeyRemoteAccess: "on"}}, users: labName},
		"nobody is named at all":  {in: contract.Inputs{Config: options{}}, says: string(KeyAllowUsers)},
		"an empty list is a list": {in: separate(options{admin: adminName, agent: agentName, KeyAllowUsers: ""}), says: string(KeyAllowUsers)},
	} {
		c, err := parseConfig(platform.Linux, tc.in)
		if tc.says != "" {
			if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("%s: %v, want a refusal with %q", name, err, tc.says)
			}
			continue
		}
		if err != nil || strings.Join(c.users, ",") != tc.users || c.agent != tc.agent {
			t.Errorf("%s: %q without %q, %v", name, c.users, c.agent, err)
		}
		if text := string(c.file()); (tc.agent != "") != strings.Contains(text, "\nDenyUsers "+agentName+"\n") {
			t.Errorf("%s: the file is\n%s", name, text)
		}
	}
}

// An administrator who comes in now still comes in after the change.
func TestNoAdministratorLosesTheWayIn(t *testing.T) {
	t.Parallel()
	const mainText = "Include /etc/ssh/sshd_config.d/*.conf\n"
	for name, tc := range map[string]struct {
		allow  string
		keys   []string            // who has one
		groups map[string][]string // sudo has admin when it is nil
		person string
		main   string // more lines of sshd_config
		own    string // the file of the kit from an earlier apply
		off    bool   // the server
		blocks string // the only reason, or empty
		note   string
	}{
		"all are named and have a key":         {allow: "admin,lab", keys: []string{adminName, labName}},
		"not named":                            {allow: labName, keys: []string{adminName, labName}, blocks: "Add admin to ssh.allow_users"},
		"not named, and the server is off":     {allow: labName, keys: []string{adminName, labName}, off: true},
		"named, with a password only":          {allow: "admin,lab", keys: []string{labName}, blocks: adminName + "/.ssh/authorized_keys first"},
		"the same, and the server is off":      {allow: "admin,lab", keys: []string{labName}, off: true, note: "admin cannot come in without a key"},
		"not named, with a password only":      {allow: labName, keys: []string{labName}, note: "A password no longer gets this account in"},
		"the person who runs this":             {allow: labName, keys: []string{labName}, groups: map[string][]string{}, person: otherName, blocks: "add First.Last to ssh.allow_users"},
		"the older group of Ubuntu":            {allow: labName, keys: []string{adminName, labName}, groups: map[string][]string{adminName: {adminName}}, blocks: "Add admin"},
		"root with a key":                      {allow: labName, keys: []string{rootAccount, labName}, groups: map[string][]string{"sudo": {rootAccount}}, note: "root comes in over SSH with a key now"},
		"nobody has a key":                     {allow: "admin,lab", blocks: "No account could come in"},
		"no such account":                      {allow: "lab,nobody-01", keys: []string{adminName, labName}, groups: map[string][]string{}, blocks: "There is no account nobody-01"},
		"kept out by an earlier apply":         {allow: labName, keys: []string{adminName, labName}, own: "AllowUsers lab\n"},
		"let in by an earlier apply":           {allow: labName, keys: []string{adminName, labName}, own: "AllowUsers admin lab\n", blocks: "Add admin"},
		"the key went after an earlier apply":  {allow: "admin,lab", keys: []string{labName}, own: "AllowUsers admin lab\n", note: "admin cannot come in without a key"},
		"the keys are elsewhere":               {allow: labName, keys: []string{labName}, main: "AuthorizedKeysFile .ssh/authorized_keys /keys/%k\n", blocks: "Add admin"},
		"a program has more keys":              {allow: labName, keys: []string{labName}, main: "AuthorizedKeysCommand /bin/keys\n", blocks: "Add admin"},
		"the standard line of macOS":           {allow: "admin,lab", keys: []string{labName}, main: "AuthorizedKeysFile\t.ssh/authorized_keys\n", blocks: "Put a public key into"},
		"the agents are no administrator here": {allow: labName, keys: []string{agentName, labName}, groups: map[string][]string{"sudo": {agentName}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			write(t, filepath.Join(root, linuxMain), mainText+tc.main, 0o600)
			if tc.own != "" {
				write(t, filepath.Join(root, linuxOwn), tc.own, 0o600)
			}
			for _, who := range tc.keys {
				write(t, filepath.Join(root, "/home", who, ".ssh/authorized_keys"), "# mine\n"+edKey()+device+"\n", 0o600)
			}
			if tc.groups == nil {
				tc.groups = map[string][]string{"sudo": {adminName}}
			}
			host := platform.HostReader{Root: root}
			p := &part{folder: "/etc/ssh", o: Options{
				Host: host, OS: platform.Linux, Person: tc.person,
				Accounts: names{accounts: []string{adminName, labName, agentName, otherName, rootAccount}, groups: tc.groups},
			}}
			c, err := parseConfig(platform.Linux, separate(map[contract.ConfigKey]string{KeyAllowUsers: tc.allow, accounts.ConfigKeyAgent: agentName}))
			if err != nil {
				t.Fatal(err)
			}
			now, err := readSettings(host, linuxMain, linuxOwn)
			if err != nil {
				t.Fatal(err)
			}
			var w managed.Want
			if err := p.people(t.Context(), c, now, !tc.off, &w); err != nil {
				t.Fatal(err)
			}
			if text := strings.Join(w.Blocked, "|"); (tc.blocks == "") != (text == "") || !strings.Contains(text, tc.blocks) || len(w.Blocked) > 1 {
				t.Errorf("blocked = %q, want one with %q", w.Blocked, tc.blocks)
			}
			if text := strings.Join(w.Notes, "|"); (tc.note == "") != (text == "") || !strings.Contains(text, tc.note) {
				t.Errorf("notes = %q, want one with %q", w.Notes, tc.note)
			}
		})
	}
}

// TestAdministratorsMainGroupSudo: on Ubuntu a second administrator whose main group is
// sudo is not on the list of the group, and still loses the way in when the change
// leaves the account out.
func TestAdministratorsMainGroupSudo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write(t, filepath.Join(root, linuxMain), "Include /etc/ssh/sshd_config.d/*.conf\n", 0o600)
	for _, who := range []string{adminName, labName, otherName} {
		write(t, filepath.Join(root, "/home", who, ".ssh/authorized_keys"), edKey()+device+"\n", 0o600)
	}
	host := platform.HostReader{Root: root}
	p := &part{folder: "/etc/ssh", o: Options{Host: host, OS: platform.Linux, Accounts: names{
		accounts: []string{adminName, labName, agentName, otherName},
		groups:   map[string][]string{"sudo": {adminName}},
		main:     map[string]string{otherName: "sudo"},
	}}}
	c, err := parseConfig(platform.Linux, separate(map[contract.ConfigKey]string{KeyAllowUsers: "admin,lab", accounts.ConfigKeyAgent: agentName}))
	if err != nil {
		t.Fatal(err)
	}
	now, err := readSettings(host, linuxMain, linuxOwn)
	if err != nil {
		t.Fatal(err)
	}
	var w managed.Want
	if err := p.people(t.Context(), c, now, true, &w); err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(w.Blocked, "|"); !strings.Contains(text, "Add "+otherName+" to ssh.allow_users") {
		t.Errorf("blocked = %q, want one that names %s", w.Blocked, otherName)
	}
}

// TestAdministratorsUnderscoreNameOnUbuntu: on Ubuntu a name that begins with "_" can be a
// person. Only an account with a low number and no login is one of a program. The preview
// names each such account in the group, also by its main group, and says why it does not
// count.
func TestAdministratorsUnderscoreNameOnUbuntu(t *testing.T) {
	t.Parallel()
	const person, program, daemon = "_ops", "_apt", "backupd"
	root := t.TempDir()
	write(t, filepath.Join(root, linuxMain), "Include /etc/ssh/sshd_config.d/*.conf\n", 0o600)
	for _, who := range []string{adminName, labName, person, program, daemon} {
		write(t, filepath.Join(root, "/home", who, ".ssh/authorized_keys"), edKey()+device+"\n", 0o600)
	}
	host := platform.HostReader{Root: root}
	p := &part{folder: "/etc/ssh", o: Options{Host: host, OS: platform.Linux, Accounts: names{
		accounts: []string{adminName, labName, agentName, person, program, daemon},
		groups:   map[string][]string{"sudo": {adminName, person, program}},
		main:     map[string]string{daemon: "sudo"},
		system:   []string{program, daemon},
	}}}
	c, err := parseConfig(platform.Linux, separate(map[contract.ConfigKey]string{KeyAllowUsers: "admin,lab", accounts.ConfigKeyAgent: agentName}))
	if err != nil {
		t.Fatal(err)
	}
	now, err := readSettings(host, linuxMain, linuxOwn)
	if err != nil {
		t.Fatal(err)
	}
	var w managed.Want
	if err := p.people(t.Context(), c, now, true, &w); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(w.Blocked, "|")
	if !strings.Contains(text, "Add "+person+" to ssh.allow_users") || strings.Contains(text, program) || strings.Contains(text, daemon) {
		t.Errorf("blocked = %q, want one for %s and none for %s or %s", w.Blocked, person, program, daemon)
	}
	notes := strings.Join(w.Notes, "|")
	for _, name := range []string{program, daemon} {
		if !strings.Contains(notes, name+" is in a group of the administrators and is not counted, because it looks like an account of the system: number 105") ||
			!strings.Contains(notes, "SFTP or forwarding, that ends. To keep it, add "+name+" to ssh.allow_users") || strings.Contains(notes, "nobody can sign in") {
			t.Errorf("the preview does not name %s and why it does not count: %q", name, w.Notes)
		}
	}
}

// A Mac can have a list of its own for Remote Login, and a group can hold other groups. On
// a new macOS 26.5.2 the group com.apple.access_ssh has no members and holds admin.
func TestTheGroupsOfAMac(t *testing.T) {
	t.Parallel()
	const ops = "lab-ops"
	fresh := map[string][]string{macAccess: nil, "admin": {rootAccount, adminName}}
	throughAdmin := map[string][]string{macAccess: {"admin"}}
	for name, tc := range map[string]struct {
		allow   string
		keys    []string
		groups  map[string][]string
		inside  map[string][]string
		unclear []string
		blocks  string
		note    string
	}{
		"no list": {allow: "admin,lab", keys: []string{adminName, labName}, groups: map[string][]string{"admin": {adminName}}},
		"an administrator comes in through admin": {allow: adminName, keys: []string{adminName}, groups: fresh, inside: throughAdmin},
		"a key alone does not let lab in": {allow: "admin,lab", keys: []string{adminName, labName}, groups: fresh, inside: throughAdmin,
			note: "lab has no key that is sure to work: this Mac does not let lab use Remote Login"},
		"nobody named may use it": {allow: labName, keys: []string{labName}, groups: map[string][]string{macAccess: nil, "admin": nil},
			blocks: "this Mac does not let lab use Remote Login. Add the account in System Settings"},
		"macOS does not say it": {allow: labName, keys: []string{labName}, groups: map[string][]string{macAccess: {labName}, "admin": {labName}}, unclear: []string{labName},
			blocks: "macOS does not say whether lab may use Remote Login"},
		"an administrator through another group": {allow: labName, keys: []string{adminName, labName},
			groups: map[string][]string{"admin": {labName}, ops: {adminName}}, inside: map[string][]string{"admin": {ops}},
			blocks: "admin is an administrator, has a key and could no longer come in"},
		"perhaps an administrator": {allow: labName, keys: []string{adminName, labName}, groups: map[string][]string{"admin": {labName}}, unclear: []string{adminName},
			blocks: "admin may be an administrator (macOS gives no clear answer), has a key"},
		"an administrator without Remote Login loses nothing": {allow: labName, keys: []string{adminName, labName},
			groups: map[string][]string{macAccess: {labName}, "admin": {adminName}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			write(t, filepath.Join(root, linuxMain), "Include /etc/ssh/sshd_config.d/*.conf\n", 0o600)
			for _, who := range tc.keys {
				write(t, filepath.Join(root, "/home", who, ".ssh/authorized_keys"), edKey()+device+"\n", 0o600)
			}
			host := platform.HostReader{Root: root}
			p := &part{folder: "/etc/ssh", o: Options{Host: host, OS: platform.Darwin, Accounts: names{
				accounts: []string{adminName, labName, agentName, "_www"}, groups: tc.groups, inside: tc.inside, unclear: tc.unclear,
			}}}
			c, err := parseConfig(platform.Darwin, separate(map[contract.ConfigKey]string{KeyAllowUsers: tc.allow, accounts.ConfigKeyAgent: agentName}))
			if err != nil {
				t.Fatal(err)
			}
			now, err := readSettings(host, linuxMain, linuxOwn)
			if err != nil {
				t.Fatal(err)
			}
			var w managed.Want
			if err := p.people(t.Context(), c, now, true, &w); err != nil {
				t.Fatal(err)
			}
			if text := strings.Join(w.Blocked, "|"); (tc.blocks == "") != (text == "") || !strings.Contains(text, tc.blocks) {
				t.Errorf("blocked = %q, want one with %q", w.Blocked, tc.blocks)
			}
			if text := strings.Join(w.Notes, "|"); (tc.note == "") != (text == "") || !strings.Contains(text, tc.note) {
				t.Errorf("notes = %q, want one with %q", w.Notes, tc.note)
			}
		})
	}
}

// No preview has an address from a file of the person.
func TestAddressesOfOtherFilesAreNotShown(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write(t, filepath.Join(root, linuxMain), "Include /etc/ssh/sshd_config.d/*.conf\nListenAddress 192.0.2.7\nAllowUsers lab@192.0.2.9 other\n", 0o600)
	now, err := readSettings(platform.HostReader{Root: root}, linuxMain, linuxOwn)
	if err != nil {
		t.Fatal(err)
	}
	blocked, notes := now.conflicts(config{users: []string{labName}, port: defaultPort}, func(string) ([]string, bool) { return nil, false })
	text := strings.Join(append(blocked, notes...), "\n")
	if strings.Contains(text, "192.0.2") || !strings.Contains(text, "listenaddress (an address)") || !strings.Contains(text, "allowusers lab@(an address) other") {
		t.Errorf("the preview says\n%s", text)
	}
}
