package ssh

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin/darwintest"
)

const (
	linuxMain = "/etc/ssh/sshd_config"
	linuxOwn  = "/etc/ssh" + ownFile
)

func write(t *testing.T, name, text string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

func options(pairs ...string) contract.Inputs {
	out := map[contract.ConfigKey]string{KeyAllowUsers: "lab", KeyRemoteAccess: "on"}
	key := ""
	for _, word := range pairs {
		if key == "" {
			key = word
			continue
		}
		out[contract.ConfigKey(key)], key = word, ""
	}
	return contract.Inputs{Config: out}
}

func TestTheFileOfTheKit(t *testing.T) {
	t.Parallel()
	c, err := parseConfig(platform.Linux, options("ssh.allow_users", "lab, admin,lab", "ssh.port", "2222", "ssh.listen_address", "192.0.2.7"))
	if err != nil {
		t.Fatal(err)
	}
	want := `# Written by the Agent Workstation Kit. To take it out, run: wskit ssh revert
Port 2222
PermitRootLogin no
PasswordAuthentication no
KbdInteractiveAuthentication no
PubkeyAuthentication yes
AuthenticationMethods publickey
PermitEmptyPasswords no
X11Forwarding no
AllowUsers admin lab
ListenAddress 192.0.2.7
`
	if got := string(c.file()); got != want {
		t.Errorf("file =\n%s\nwant\n%s", got, want)
	}
}

func TestOptionsThatAreRefused(t *testing.T) {
	t.Parallel()
	for name, o := range map[string]struct {
		os    string
		pairs []string
		key   contract.ConfigKey
	}{
		"nobody":             {platform.Linux, []string{"ssh.allow_users", " , "}, KeyAllowUsers},
		"root":               {platform.Linux, []string{"ssh.allow_users", "lab,root"}, KeyAllowUsers},
		"a second line":      {platform.Linux, []string{"ssh.allow_users", "lab\nPermitRootLogin yes"}, KeyAllowUsers},
		"a pattern":          {platform.Linux, []string{"ssh.allow_users", "*"}, KeyAllowUsers},
		"no port":            {platform.Linux, []string{"ssh.port", "0"}, KeyPort},
		"a port too high":    {platform.Linux, []string{"ssh.port", "65536"}, KeyPort},
		"all addresses":      {platform.Linux, []string{"ssh.listen_address", "::"}, KeyListenAddress},
		"a zone":             {platform.Linux, []string{"ssh.listen_address", "2001:db8::1%x\nPort 1"}, KeyListenAddress},
		"a port on a Mac":    {platform.Darwin, []string{"ssh.port", "2222"}, KeyPort},
		"an address, on Mac": {platform.Darwin, []string{"ssh.listen_address", "192.0.2.7"}, KeyListenAddress},
	} {
		if _, err := parseConfig(o.os, options(o.pairs...)); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), string(o.key)) {
			t.Errorf("%s: %v, want ErrInvalidConfig for %s", name, err, o.key)
		}
	}
	// Nobody guesses whether the SSH server belongs on the machine.
	for text, want := range map[string]bool{"on": true, "true": true, "off": false, "false": false} {
		if c, err := parseConfig(platform.Linux, options(string(KeyRemoteAccess), text)); err != nil || c.remoteAccess != want {
			t.Errorf("incoming access %q: %t, %v, want %t", text, c.remoteAccess, err, want)
		}
	}
	for _, text := range []string{"", "no", "0"} {
		if _, err := parseConfig(platform.Linux, options(string(KeyRemoteAccess), text)); !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), string(KeyRemoteAccess)) {
			t.Errorf("incoming access %q: %v, want ErrInvalidConfig", text, err)
		}
	}
	// The plan of a machine has another word for a Mac.
	in := options("ssh.port", "2222")
	in.Platform.OS = "macos"
	if err := CheckOptions(in); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("CheckOptions with another port on a Mac = %v", err)
	}
}

func TestWhatOtherFilesSay(t *testing.T) {
	t.Parallel()
	const include = "Include /etc/ssh/sshd_config.d/*.conf\n"
	const lists = include + "AllowGroups none-01\nAllowGroups staff wheel-*\n"
	for name, c := range map[string]struct {
		main    string
		extra   map[string]string
		address string // ssh.listen_address
		unknown bool   // the system cannot list the groups
		mac     bool
		blocks  string // a part of the only reason, or empty
		note    string
	}{
		"Ubuntu as it comes":         {main: include + "KbdInteractiveAuthentication no\nX11Forwarding yes\nSubsystem sftp /usr/lib/openssh/sftp-server\n"},
		"after the kit":              {main: include, extra: map[string]string{"50-cloud-init.conf": "PasswordAuthentication yes\n"}},
		"before the kit":             {main: include, extra: map[string]string{"00-agent-fleet.conf": "PasswordAuthentication yes\n"}, blocks: "00-agent-fleet.conf sets passwordauthentication yes, and the SSH server reads it before the kit"},
		"before, and the same":       {main: include, extra: map[string]string{"00-agent-fleet.conf": "PasswordAuthentication no\n"}},
		"above the Include":          {main: "PermitRootLogin=yes\n" + include, blocks: "sshd_config sets permitrootlogin yes"},
		"no Include":                 {main: "PermitRootLogin no\n", blocks: "does not read the folder"},
		"an Include for some":        {main: "Match User lab\n" + include, blocks: "does not read the folder"},
		"an Include after Match all": {main: "Match User lab\nX11Forwarding no\nMatch all\n" + include, blocks: "only below a Match"},
		"another pattern":            {main: "Include sshd_config.d/5*.conf\n", blocks: "does not read the folder"},
		"for some connections":       {main: include + "Match Address 192.0.2.0/24\n  PasswordAuthentication yes\n", blocks: "for some connections"},
		"an earlier name":            {main: "ChallengeResponseAuthentication yes\n" + include, blocks: "challengeresponseauthentication yes"},
		"more accounts":              {main: include + "AllowUsers other\n", blocks: "adds these accounts"},
		"the same accounts":          {main: include + "AllowUsers lab\n"},
		"the same, for some":         {main: include + "Match Address 192.0.2.0/24\nAllowUsers lab\n", blocks: "adds these accounts"},
		"a comment":                  {main: include + "# AllowUsers other\nPermitRootLogin \"no\" # yes\n"},
		"a Match in another file":    {main: include + "PasswordAuthentication no\n", extra: map[string]string{"60-x.conf": "Match User lab\nBanner none\n"}},

		// Who is kept out.
		"lab is denied":             {main: include + "DenyUsers other lab\n", blocks: "can keep out lab"},
		"denied by a pattern":       {main: include + "DenyUsers l?b*\n", blocks: "can keep out lab"},
		"denied from an address":    {main: include + "DenyUsers lab@192.0.2.*\n", blocks: "denyusers lab@(an address), which can keep out lab"},
		"another account is denied": {main: include + "DenyUsers other la\n"},
		"a group of lab is denied":  {main: include + "DenyGroups staff\n", blocks: "can keep out lab"},
		"another group is denied":   {main: include + "DenyGroups other sta\n"},
		"groups nobody can list":    {main: include + "DenyGroups other\n", unknown: true, blocks: "can keep out lab"},
		"no group of lab is let in": {main: include + "AllowGroups other\n", blocks: "can keep out lab"},
		"a group of lab is let in":  {main: include + "AllowGroups staff\n"},
		"let in by one of two":      {main: lists},
		"denied for some":           {main: include + "Match Address 192.0.2.0/24\nDenyUsers lab\n", blocks: "can keep out lab"},
		"denied for others":         {main: include + "Match User other\nDenyGroups staff\n"},

		// What a Match does.
		"Match all, after the kit":     {main: include + "Match all\nPasswordAuthentication yes\n", blocks: "for some connections"},
		"after the end of a Match":     {main: include + "Match User other\nBanner none\nMatch all\nPermitRootLogin yes\n", blocks: "permitrootlogin yes"},
		"keys elsewhere for lab":       {main: include + "Match User l*,!other\nAuthorizedKeysFile /etc/keys\n", blocks: "cannot judge what that means for lab"},
		"keys elsewhere for the group": {main: include + "Match Group staff\nAuthorizedKeysFile /etc/keys\n", blocks: "cannot judge what that means for lab"},
		"keys elsewhere for others":    {main: include + "Match User other,!lab Address 192.0.2.0/24\nAuthorizedKeysFile /etc/keys\n"},
		"for another group":            {main: include + "Match Group sftp\nAuthorizedKeysFile /etc/keys\n"},
		"an unknown setting for all":   {main: include + "Match Version x\nSomethingNew yes\n", blocks: "cannot judge what that means for lab"},
		"a folder for sftp":            {main: include + "Match Group sftp\nChrootDirectory /srv\nForceCommand internal-sftp\nAllowTcpForwarding no\n"},

		// How people sign in.
		"two factors":            {main: include + "AuthenticationMethods publickey,keyboard-interactive\n", blocks: "lets people in with a key and nothing else"},
		"any way, after the kit": {main: include + "AuthenticationMethods any\n"},
		"any way, for some":      {main: include + "Match User lab\nAuthenticationMethods any\n", blocks: "with a key and nothing else"},
		"any way, before":        {main: "AuthenticationMethods any\n" + include, blocks: "with a key and nothing else"},
		"GSSAPI is on":           {main: "GSSAPIAuthentication yes\nHostbasedAuthentication yes\n" + include},

		// Where the server listens.
		"a second port":                 {main: include + "Port 2200\n", blocks: "would listen on that port too"},
		"the same port":                 {main: include + "Port 22\n"},
		"a port on a Mac":               {main: include + "Port 2200\nListenAddress 192.0.2.8\n", mac: true},
		"another address":               {main: include + "ListenAddress 192.0.2.8\n", address: "192.0.2.7", blocks: "listenaddress (an address), so the SSH server would listen where"},
		"every address":                 {main: include + "ListenAddress ::\n", address: "192.0.2.7", blocks: "would listen where"},
		"the same address":              {main: include + "ListenAddress 192.0.2.7:22\n", address: "192.0.2.7"},
		"an address that nobody wanted": {main: include + "ListenAddress 192.0.2.8\n", note: "listens only on the addresses"},
		"an address, another port":      {main: include + "ListenAddress [2001:db8::8]:2200\n", blocks: "would listen where"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			write(t, filepath.Join(root, linuxMain), c.main, 0o600)
			for file, text := range c.extra {
				write(t, filepath.Join(root, "/etc/ssh/sshd_config.d", file), text, 0o600)
			}
			own, err := parseConfig(platform.Linux, options("ssh.listen_address", c.address))
			if err != nil {
				t.Fatal(err)
			}
			own.mac = c.mac
			groups := func(string) ([]string, bool) { return []string{"lab", "staff"}, !c.unknown }
			// The preview says the same before and after the file of the kit is there.
			for _, when := range []string{"before", "after"} {
				if when == "after" {
					write(t, filepath.Join(root, linuxOwn), string(own.file()), 0o600)
				}
				now, err := readSettings(platform.HostReader{Root: root}, linuxMain, linuxOwn)
				if err != nil {
					t.Fatal(err)
				}
				blocked, notes := now.conflicts(own, groups)
				if strings.Contains(strings.Join(append(blocked, notes...), "\n"), "192.0.2.") {
					t.Errorf("%s: the preview has an address: %q %q", when, blocked, notes)
				}
				if text := strings.Join(blocked, "|"); (c.blocks == "") != (text == "") || !strings.Contains(text, c.blocks) || len(blocked) > 1 {
					t.Errorf("%s: blocked = %q, want one with %q", when, blocked, c.blocks)
				}
				if text := strings.Join(notes, "|"); (c.note == "") != (text == "") || !strings.Contains(text, c.note) {
					t.Errorf("%s: notes = %q, want one with %q", when, notes, c.note)
				}
			}
		})
	}
}

func TestSettingsThatCannotBeRead(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"a loop":               "Include /etc/ssh/sshd_config\n",
		"an open quote":        "Banner \"x\n",
		"a pattern for a path": "Include /etc/*/x.conf\n",
		"a bad pattern":        "Include /etc/ssh/sshd_config.d/[x\n",
		"an empty Match":       "Match\nBanner none\n",
	} {
		root := t.TempDir()
		write(t, filepath.Join(root, linuxMain), text, 0o600)
		write(t, filepath.Join(root, linuxOwn), "x y\n", 0o600)
		if _, err := readSettings(platform.HostReader{Root: root}, linuxMain, linuxOwn); !errors.Is(err, errUnreadable) {
			t.Errorf("%s: %v, want errUnreadable", name, err)
		}
	}
}

// macOS keeps the algorithms of the server behind a link of its own,
// /etc/ssh/crypto.conf. sshd follows a link, so the kit has to read what is behind it.
func TestSettingsBehindALink(t *testing.T) {
	t.Parallel()
	const folder = "/private/etc/ssh"
	for name, owner := range map[string]int{"of root": 0, "of somebody else": 501} {
		root := t.TempDir()
		write(t, filepath.Join(root, folder, "sshd_config"), "Include /etc/ssh/sshd_config.d/*\n", 0o600)
		write(t, filepath.Join(root, folder, "sshd_config.d/100-macos.conf"), "UsePAM yes\nInclude /etc/ssh/crypto.conf\n", 0o600)
		write(t, filepath.Join(root, folder, "crypto/apple.conf"), "PasswordAuthentication yes\n", 0o600)
		if err := os.Symlink("crypto/apple.conf", filepath.Join(root, folder, "crypto.conf")); err != nil {
			t.Fatal(err)
		}
		now, err := readSettings(platform.HostReader{Root: root, Owner: func(string) int { return owner }}, folder+"/sshd_config", folder+ownFile)
		if owner != 0 {
			if !errors.Is(err, errUnreadable) || !errors.Is(err, platform.ErrUnsafeLink) {
				t.Errorf("a link %s: %v, want errUnreadable and ErrUnsafeLink", name, err)
			}
			continue
		}
		if got := now.all("passwordauthentication"); err != nil || !slices.Equal(got, []string{"yes"}) {
			t.Errorf("a link %s: read %q, %v", name, got, err)
		}
	}
}

func TestWhatTheServerSays(t *testing.T) {
	t.Parallel()
	c, err := parseConfig(platform.Linux, options("ssh.allow_users", "lab,admin", "ssh.port", "2222", "ssh.listen_address", "192.0.2.7"))
	if err != nil {
		t.Fatal(err)
	}
	c.agent = agentName
	good := []string{
		"port 2222", "permitrootlogin no", "passwordauthentication no", "kbdinteractiveauthentication no", "pubkeyauthentication yes",
		"authenticationmethods publickey", "permitemptypasswords no", "x11forwarding no", "allowusers lab", "allowusers admin",
		"listenaddress 192.0.2.7:2222", "denyusers agent-01", "usepam yes",
	}
	groups := func(string) ([]string, bool) { return []string{"lab", "staff"}, true }
	wrongIn := func(name string, lines ...string) string { return c.wrongIn(strings.Join(lines, "\n"), name, groups) }
	for _, name := range []string{labName, agentName} {
		if wrong := wrongIn(name, good...); wrong != "" {
			t.Errorf("a good answer about %s: %s", name, wrong)
		}
	}
	for i, line := range good[:len(good)-1] {
		if wrongIn(labName, slices.Delete(slices.Clone(good), i, i+1)...) == "" {
			t.Errorf("without %q the answer is good", line)
		}
	}
	for line, want := range map[string]string{
		"allowusers other":                "lets these accounts in: admin lab other",
		"port 2200":                       "also listens on port 2200",
		"listenaddress 192.0.2.8:2222":    "also listens on another address",
		"listenaddress [::]:2222":         "also listens on another address",
		"listenaddress 192.0.2.7:2200":    "also listens on another address or port",
		"denyusers lab@192.0.2.9":         "can keep lab out: denyusers agent-01 lab@(an address)",
		"denygroups other staff":          "can keep lab out: denygroups",
		"allowgroups other":               "can keep lab out: allowgroups other",
		"authenticationmethods any":       "authenticationmethods is",
		"refuseconnection yes":            "refuses every connection of lab",
		"gssapiauthentication yes":        "", // AuthenticationMethods rules it out
		"allowgroups staff":               "",
		"denygroups other":                "",
		"refuseconnection no":             "",
		"hostbasedauthentication yes\n\n": "",
	} {
		if wrong := wrongIn(labName, append(slices.Clone(good), line)...); (want == "") != (wrong == "") || !strings.Contains(wrong, want) || strings.Contains(wrong, "192.0.2") {
			t.Errorf("with %q: %q, want %q", line, wrong, want)
		}
	}
	// macOS listens for the server, so its own ports do not count there.
	c.mac, c.address = true, ""
	if wrong := wrongIn(labName, append(slices.Clone(good), "port 2200")...); wrong != "" {
		t.Errorf("another port in the settings of a Mac: %s", wrong)
	}
}

// tools are made-up programs that write down how they were called.
func tools(t *testing.T, scripts map[string]string) (dir string, calls func() string) {
	t.Helper()
	dir = t.TempDir()
	log := filepath.Join(dir, "calls")
	for name, body := range scripts {
		write(t, filepath.Join(dir, name), "#!/bin/sh\necho \""+name+" $*\" >> '"+log+"'\n"+body+"\n", 0o700)
	}
	return dir, func() string {
		data, err := os.ReadFile(log) //nolint:gosec // in the test's own folder
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return string(data)
	}
}

func shell(t *testing.T, script string, args ...string) error {
	t.Helper()
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), shellProgram, append([]string{"-c", script, "sh"}, args...)...) //nolint:gosec // the script of this package
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	return err //nolint:wrapcheck // the test looks at it
}

func TestTheCheckAsksWithAKeyOfItsOwn(t *testing.T) {
	t.Parallel()
	const folderIsThere = `[ -f "$2" ] && [ -d "${0%/*}/run" ]`
	for name, c := range map[string]struct {
		sshd  string
		ok    bool
		there bool   // the folder that sshd wants, before
		state string // what systemctl prints about the server
		stays bool   // the folder, after
	}{
		"good settings":           {sshd: folderIsThere, ok: true, state: "echo inactive"},
		"bad settings":            {sshd: "exit 255", state: "echo failed"},
		"a folder of the system":  {sshd: folderIsThere, ok: true, there: true, state: "echo inactive", stays: true},
		"the server started":      {sshd: folderIsThere, ok: true, state: "echo activating", stays: true},
		"systemctl says nothing":  {sshd: folderIsThere, ok: true, state: "exit 1", stays: true},
		"it starts in the moment": {sshd: folderIsThere, ok: true, state: `if [ -d "${0%/*}/run" ]; then echo inactive; else echo active; fi`, stays: true},
	} {
		dir, calls := tools(t, map[string]string{"sshd": c.sshd, "ssh-keygen": `for last; do :; done; : > "$last"`, "systemctl": c.state})
		folder := filepath.Join(dir, "run")
		if c.there {
			if err := os.Mkdir(folder, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		err := shell(t, checkScript, filepath.Join(dir, "sshd"), filepath.Join(dir, "ssh-keygen"), folder, dir, filepath.Join(dir, "systemctl"), "-t")
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := os.Stat(folder); (err == nil) != c.stays {
			t.Errorf("%s: the folder that sshd wants is there: %t, want %t", name, err == nil, c.stays)
		}
		_, after, ok := strings.Cut(calls(), "sshd -h ")
		after, _, _ = strings.Cut(after, "\n")
		key, args, _ := strings.Cut(after, " ")
		if !ok || args != "-t" {
			t.Errorf("%s: calls = %q", name, calls())
		}
		if _, err := os.Stat(filepath.Dir(key)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the key is still there: %v", name, err)
		}
	}
	// Somebody took the server away. There is nothing to check, so an undo goes on.
	if err := shell(t, checkScript, "/nowhere/sshd", "/nowhere/ssh-keygen", noFolder, "/nowhere", "/nowhere/systemctl", "-t"); err != nil {
		t.Errorf("without sshd: %v", err)
	}
}

// On a Mac launchd runs the check, and sshd needs no folder there.
func TestTheCheckOnAMac(t *testing.T) {
	t.Parallel()
	darwintest.CheckJobFile(t, platform.LaunchSpec{Name: "check", Argv: (&part{o: Options{OS: platform.Darwin}}).ask("-t")})

	for sshd, ok := range map[string]bool{"exit 0": true, "exit 255": false} {
		dir, calls := tools(t, map[string]string{"sshd": sshd, "ssh-keygen": "exit 0"})
		err := shell(t, checkScript, filepath.Join(dir, "sshd"), filepath.Join(dir, "ssh-keygen"), noFolder, dir, "/nowhere/systemctl", "-t")
		if (err == nil) != ok || !strings.Contains(calls(), "sshd -h ") {
			t.Errorf("sshd with %q: %v, calls = %q", sshd, err, calls())
		}
		left, err := filepath.Glob(filepath.Join(dir, "wskit-*"))
		if _, folder := os.Stat(noFolder); err != nil || len(left) > 0 || !errors.Is(folder, os.ErrNotExist) {
			t.Errorf("the check left %q, %v, and a folder %s: %v", left, err, noFolder, folder)
		}
	}
}

func TestReloadOnUbuntu(t *testing.T) {
	t.Parallel()
	// The socket is active after a start or restart that does not fail.
	const systemd = `case "$*" in
"show"*) echo "$BOOT" ;;
"is-active --quiet ssh.socket") [ "$SOCKET" = active ] || [ -e "$0.started" ] ;;
"is-failed --quiet ssh.socket") [ "$SOCKET" = failed ] && [ ! -e "$0.started" ] ;;
"is-enabled --quiet ssh.socket") [ "$SOCKET" != off ] ;;
"is-active --quiet ssh.service") [ "$SERVICE" = active ] ;;
"stop ssh.service") [ "$STOP" != fails ] ;;
"start ssh.socket"|"restart ssh.socket") [ "$START" != fails ] && : > "$0.started" ;;
esac`
	for name, c := range map[string]struct {
		env    string
		want   []string // the changes after daemon-reload
		ok     bool
		noted  bool // the note says that the socket was active before
		leaves bool // the note is there afterwards
	}{
		// The note goes once the socket is seen active again.
		"the socket listens": {"BOOT=disabled SOCKET=active", []string{"stop ssh.service", "restart ssh.socket"}, true, false, false},
		"the restart fails":  {"BOOT=disabled SOCKET=active START=fails", []string{"stop ssh.service", "restart ssh.socket"}, false, false, true},
		// A cut between the reset and the start left the socket stopped with the note: a
		// second try starts it.
		"cut before the start":       {"BOOT=disabled SOCKET=enabled", []string{"start ssh.socket"}, true, true, false},
		"stopped by a person":        {"BOOT=disabled SOCKET=enabled", nil, true, false, false},
		"enabled, stopped, a server": {"BOOT=disabled SOCKET=enabled SERVICE=active", []string{"reload-or-restart ssh.service"}, true, false, false},
		// A restart that failed, such as with a port that the timer then took back: it was
		// active before, so it is active again, whatever the settings are.
		"the restart failed":    {"BOOT=disabled SOCKET=failed", []string{"reset-failed ssh.socket", "start ssh.socket"}, true, true, false},
		"the start fails again": {"BOOT=disabled SOCKET=failed START=fails", []string{"reset-failed ssh.socket", "start ssh.socket"}, false, true, true},
		// Failed, and nobody noted it active: it stays as it is.
		"failed, not noted":          {"BOOT=disabled SOCKET=failed", nil, true, false, false},
		"failed, a server alone":     {"BOOT=enabled SOCKET=failed SERVICE=active", []string{"reload-or-restart ssh.service"}, true, true, true},
		"the service does not stop":  {"BOOT=disabled SOCKET=active STOP=fails", []string{"stop ssh.service"}, false, false, true},
		"the server alone":           {"BOOT=enabled SOCKET=off SERVICE=active", []string{"reload-or-restart ssh.service"}, true, false, false},
		"nothing runs":               {"BOOT=disabled SOCKET=off", nil, true, false, false},
		"the undo masked it again":   {"BOOT=masked SOCKET=off SERVICE=active", []string{"stop ssh.service"}, true, false, false},
		"masked, and it is stopped":  {"BOOT=masked SOCKET=off", []string{"stop ssh.service"}, true, false, false},
		"masked with an open socket": {"BOOT=masked SOCKET=active", []string{"stop ssh.service"}, true, false, false},
	} {
		dir, calls := tools(t, map[string]string{"systemctl": c.env + "\n" + systemd})
		note := filepath.Join(dir, "run", "ssh-socket-was-active")
		if c.noted {
			write(t, note, "", 0o600)
		}
		if err := shell(t, reloadScript, filepath.Join(dir, "systemctl"), note); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := os.Stat(note); (err == nil) != c.leaves {
			t.Errorf("%s: the note is there: %v, want %t", name, err, c.leaves)
		}
		var changes []string
		for line := range strings.Lines(calls()) {
			line = strings.TrimSpace(strings.TrimPrefix(line, "systemctl "))
			if !strings.HasPrefix(line, "show") && !strings.HasPrefix(line, "is-") {
				changes = append(changes, line)
			}
		}
		if want := append([]string{"daemon-reload"}, c.want...); !slices.Equal(changes, want) {
			t.Errorf("%s: changes = %q, want %q", name, changes, want)
		}
	}
}
