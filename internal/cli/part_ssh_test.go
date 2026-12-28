package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
	"github.com/sathyassn/agent-workstation-kit/internal/units/ssh"
)

const (
	sshOwnUbuntu = "/etc/ssh/sshd_config.d/00-agent-workstation-kit.conf"
	sshOwnMac    = "/private/etc/ssh/sshd_config.d/00-agent-workstation-kit.conf"
	sshHomes     = "/home/"
	sshLabConfig = "topology = 'separate'\nremote_access = true\n[accounts]\nsetup = 'admin'\nagent = 'agent-01'\npeople = ['lab']\n"
	sshLabel     = "com.openssh.sshd"
	sshPlist     = "/System/Library/LaunchDaemons/ssh.plist"
	sshKeys      = "/.ssh/authorized_keys"
)

// sshAccounts are the accounts of the made-up machine: the administrator, a person and
// the agents.
type sshAccounts struct{}

func (sshAccounts) Account(_ context.Context, name string) (contract.AccountEntry, bool, error) {
	return contract.AccountEntry{Name: name, UID: os.Getuid(), Home: sshHomes + name}, slices.Contains([]string{"admin", "lab", "agent-01"}, name), nil
}

// sshPublicKey is a line of authorized_keys. Nobody has the private half of the key.
func sshPublicKey() string {
	const kind = "ssh-ed25519"
	blob := append([]byte{0, 0, 0, byte(len(kind))}, kind...)
	blob = append(blob, 0, 0, 0, 32)
	blob = append(blob, bytes.Repeat([]byte{7}, 32)...)
	return kind + " " + base64.StdEncoding.EncodeToString(blob) + " other-device\n"
}

func (sshAccounts) Group(_ context.Context, name string) (contract.GroupEntry, bool, error) {
	if name == "admin" || name == "sudo" {
		return contract.GroupEntry{Name: name, Members: []string{"root", "admin"}}, true, nil
	}
	return contract.GroupEntry{}, false, nil
}

func (s sshAccounts) InGroup(ctx context.Context, group, user string) (in, known bool, err error) {
	entry, _, err := s.Group(ctx, group)
	return slices.Contains(entry.Members, user), true, err
}

func (sshAccounts) Names(context.Context) ([]string, error) {
	return []string{"admin", "agent-01", "lab"}, nil
}

func sshOn() map[string]platformtest.Unit {
	return map[string]platformtest.Unit{"ssh.service": {File: "disabled"}, "ssh.socket": {File: "enabled", Active: "active"}}
}

func sshNeverOn() map[string]platformtest.Unit {
	return map[string]platformtest.Unit{"ssh.service": {File: "disabled"}, "ssh.socket": {File: "disabled"}}
}

// opsAccounts has a second administrator, _ops, a person whose name begins with "_".
type opsAccounts struct{ sshAccounts }

const opsName = "_ops"

func (a opsAccounts) Account(ctx context.Context, name string) (contract.AccountEntry, bool, error) {
	if name == opsName {
		return contract.AccountEntry{Name: name, UID: os.Getuid(), Home: sshHomes + name, Shell: "/bin/bash"}, true, nil
	}
	return a.sshAccounts.Account(ctx, name)
}

func (a opsAccounts) Group(ctx context.Context, name string) (contract.GroupEntry, bool, error) {
	g, found, err := a.sshAccounts.Group(ctx, name)
	if name == "sudo" {
		g.Members = append(slices.Clone(g.Members), opsName)
	}
	return g, found, err
}

func (a opsAccounts) InGroup(ctx context.Context, group, user string) (in, known bool, err error) {
	g, _, err := a.Group(ctx, group)
	return slices.Contains(g.Members, user), true, err
}

func (a opsAccounts) Names(ctx context.Context) ([]string, error) {
	names, err := a.sshAccounts.Names(ctx)
	return append(names, opsName), err
}

// TestSSHKeepsAnUnderscoreAdministrator: on Ubuntu an administrator named _ops with a key
// is a person, and the preview stops before the change leaves the account out.
func TestSSHKeepsAnUnderscoreAdministrator(t *testing.T) {
	t.Parallel()
	j, server := sshJourney(false, sshOn())
	server.accounts = opsAccounts{}
	lab, _ := j.lab(t)
	writeLabFile(t, filepath.Join(lab.root, sshHomes+opsName+sshKeys), sshPublicKey())
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, sshLabConfig)
	doc := lab.preview(t, "ssh", "apply", "--config", file)
	if !strings.Contains(strings.Join(doc.BlockedBy, "\n"), opsName+" is an administrator, has a key and could no longer come in") {
		t.Errorf("blocked by %q, want %s named", doc.BlockedBy, opsName)
	}
}

// kitMask gives unit in the lab the mask of the part packages: its link to /dev/null and
// its record.
func kitMask(t *testing.T, lab *partsLab, unit string) {
	t.Helper()
	link := filepath.Join(lab.root, "/etc/systemd/system", unit)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil { //nolint:gosec // the mode of the systemd folder in the lab
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/null", link); err != nil {
		t.Fatal(err)
	}
	if err := writeMaskRecord(lab.root, unit); err != nil {
		t.Fatal(err)
	}
}

// TestSSHTakesAwayTheMasksOfPackages: on Ubuntu the part packages masks the SSH server that
// it installs, and keeps a record of it. The part ssh then turns the server on without a
// question, and its undo puts the masks back.
// The undo puts each unit back exactly as before, also below the mask: a socket that was
// disabled there stays disabled.
func TestSSHTakesAwayTheMasksOfPackages(t *testing.T) {
	t.Parallel()
	for _, under := range []string{"enabled", "disabled"} {
		t.Run("socket "+under+" below the mask", func(t *testing.T) {
			t.Parallel()
			j, server := sshJourney(false, map[string]platformtest.Unit{
				"ssh.service": {File: "masked", Under: "disabled"}, "ssh.socket": {File: "masked", Under: under},
			})
			lab, _ := j.lab(t)
			kitMask(t, lab, "ssh.service")
			kitMask(t, lab, "ssh.socket")
			before := j.machine(t, lab)
			applySSH(t, lab, j.withConfig(t)...)
			if socket := server.systemd.Unit("ssh.socket"); socket.File != "enabled" || socket.Active != "active" {
				t.Errorf("after the apply the socket is %+v", socket)
			}
			lab.want(t, contract.ExitDone, "it does not let agent-01 in", "ssh", "verify")
			undo := lab.preview(t, "ssh", "revert")
			lab.approved(t, []guard.Way{guard.Console}, "", "ssh", "revert", "--apply", "--approve-plan", undo.ApprovalPhrase)
			assertMachine(t, "after the undo", j.machine(t, lab), before)
			for unit, want := range map[string]string{"ssh.service": "disabled", "ssh.socket": under} {
				if u := server.systemd.Unit(unit); u.File != "masked" || u.Under != want {
					t.Errorf("after the undo %s is %+v, want masked over %s", unit, u, want)
				}
				if note := server.systemd.Note(unit); note != "" {
					t.Errorf("the note of %s stays: %q", unit, note)
				}
			}
		})
	}
}

// TestTurnOnBlocksMaskedSocket: a person masked a unit of the SSH server. The mask hides
// whether it starts with the machine, which an undo could not bring back, so the preview
// stops and changes nothing.
func TestTurnOnBlocksMaskedSocket(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		units  map[string]platformtest.Unit
		unmask string
	}{
		"the socket":  {map[string]platformtest.Unit{"ssh.service": {File: "disabled"}, "ssh.socket": {File: "masked", Under: "enabled"}}, "ssh.socket"},
		"the service": {map[string]platformtest.Unit{"ssh.service": {File: "masked", Under: "enabled"}, "ssh.socket": {File: "enabled", Active: "active"}}, "ssh.service"},
		"both":        {map[string]platformtest.Unit{"ssh.service": {File: "masked", Under: "disabled"}, "ssh.socket": {File: "masked", Under: "enabled"}}, "ssh.service ssh.socket"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j, _ := sshJourney(false, tc.units)
			lab, _ := j.lab(t)
			file := filepath.Join(t.TempDir(), "config.toml")
			writeLabFile(t, file, sshLabConfig)
			before := j.machine(t, lab)
			doc := lab.preview(t, "ssh", "apply", "--config", file)
			if text := strings.Join(doc.BlockedBy, "\n"); !strings.Contains(text, "the Kit cannot tell who placed the mask") || !strings.Contains(text, "systemctl unmask "+tc.unmask+"`") {
				t.Errorf("blocked by %q, want only %s named", doc.BlockedBy, tc.unmask)
			}
			assertMachine(t, "after the preview", j.machine(t, lab), before)
		})
	}
}

// sshServer answers for sshd, systemctl and launchctl.
type sshServer struct {
	lab     *partsLab
	own     string
	systemd *platformtest.Systemctl
	launchd *platformtest.Launchctl
	// broken makes sshd refuse its settings.
	broken bool
	// more is what sshd says besides for one connection, such as "user=lab,addr=...".
	more func(about string) string
	// accounts are the accounts of the machine. nil is sshAccounts.
	accounts ssh.Accounts
	// socketNoted is the note of the reload that ssh.socket was active before it
	// restarted it.
	socketNoted bool
}

func (s *sshServer) Run(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
	argv := spec.Argv
	if len(argv) > 8 && argv[4] == "/usr/sbin/sshd" {
		if s.broken {
			return contract.CommandResult{ExitCode: 255}, nil
		}
		if slices.Contains(argv, "-T") && spec.Output != nil {
			text := s.answer()
			if s.more != nil {
				text += s.more(argv[len(argv)-1])
			}
			_, err := spec.Output.Write([]byte(text))
			return contract.CommandResult{}, err
		}
		return contract.CommandResult{}, nil
	}
	if s.launchd != nil {
		return s.launchd.Command(ctx, spec)
	}
	if len(argv) == 6 && argv[4] == "/usr/bin/systemctl" { // the reload of the part
		return s.reload(ctx, spec)
	}
	return s.systemd.Command(ctx, spec)
}

// answer is what sshd says with the file of the kit.
func (s *sshServer) answer() string {
	data, _ := os.ReadFile(filepath.Join(s.lab.root, s.own)) //nolint:gosec // below the test's own folder
	return strings.ToLower(string(data))
}

// reload does the same as the shell line of the part. The real shell runs that line
// in the package ssh.
func (s *sshServer) reload(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
	do := [][]string{{"daemon-reload"}}
	active := func(name string) bool { return s.systemd.Unit(name).Active == "active" }
	restart := false
	switch {
	case s.systemd.Unit("ssh.service").File == "masked":
		if active("ssh.service") {
			do = append(do, []string{"stop", "ssh.service"})
		}
	case active("ssh.socket"):
		s.socketNoted, restart = true, true
		if active("ssh.service") {
			do = append(do, []string{"stop", "ssh.service"})
		}
		do = append(do, []string{"stop", "ssh.socket"}, []string{"start", "ssh.socket"})
	case s.socketNoted && !active("ssh.service"):
		restart = true
		do = append(do, []string{"stop", "ssh.socket"}, []string{"start", "ssh.socket"})
	}
	for _, args := range do {
		one := spec
		one.Argv = append([]string{"/usr/bin/systemctl"}, args...)
		if res, err := s.systemd.Command(ctx, one); err != nil || res.ExitCode != 0 {
			return res, err
		}
	}
	if restart {
		if !active("ssh.socket") {
			return contract.CommandResult{ExitCode: 1}, nil
		}
		s.socketNoted = false // seen active again
	}
	return contract.CommandResult{}, nil
}

func sshJourney(mac bool, units map[string]platformtest.Unit) (journey, *sshServer) {
	server := &sshServer{own: sshOwnUbuntu}
	name, folder := "ubuntu-26.04", "/etc/ssh/"
	if mac {
		name, folder, server.own = "macos-26", "/private/etc/ssh/", sshOwnMac
	}
	j := journey{
		before: map[string]string{
			folder + "sshd_config":                  "Include /etc/ssh/sshd_config.d/*\nAuthorizedKeysFile .ssh/authorized_keys\nSubsystem sftp internal-sftp\n",
			folder + "sshd_config.d/50-vendor.conf": "PasswordAuthentication yes\n",
			sshHomes + "lab" + sshKeys:              sshPublicKey(),
			sshHomes + "admin" + sshKeys:            sshPublicKey(),
			"/usr/sbin/sshd":                        "a program\n",
			"/bin/sh":                               "a shell\n",
			sshPlist:                                `<plist version="1.0"><dict><key>ProgramArguments</key><array><string>/usr/sbin/sshd</string></array><key>Disabled</key><true/></dict></plist>`,
		},
		config: sshLabConfig,
		after: map[string]string{server.own: `# Written by the Agent Workstation Kit. To take it out, run: wskit ssh revert
Port 22
PermitRootLogin no
PasswordAuthentication no
KbdInteractiveAuthentication no
PubkeyAuthentication yes
AuthenticationMethods publickey
PermitEmptyPasswords no
X11Forwarding no
AllowUsers admin lab
DenyUsers agent-01
`},
		undoSays: []string{server.own + " is removed"},
		ways:     []guard.Way{guard.PrivateNetworkSSH},
		command: func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
			return server.Run(ctx, spec)
		},
		settings: func() string {
			if mac {
				return server.launchd.State()
			}
			return server.systemd.State()
		},
	}
	j.part = func(l *partsLab) managedPart {
		server.lab = l
		goos := platform.Linux
		if mac {
			goos = platform.Darwin
			server.launchd = platformtest.NewLaunchctl(map[string]platformtest.Job{sshLabel: {Plist: sshPlist, Off: true}})
		} else {
			server.systemd = platformtest.NewSystemctl(units)
		}
		var accounts ssh.Accounts = sshAccounts{}
		if server.accounts != nil {
			accounts = server.accounts
		}
		return newSSHPart(ssh.Options{
			Accounts: accounts, Guard: l.guard, Host: labHost(l), OS: goos, Dir: "/var/lib/agent-workstation-kit/parts/ssh",
			PrivateNetwork: func(context.Context) (meshvpn.Network, error) {
				return meshvpn.Network{State: meshvpn.Up, Interface: "tailscale0"}, nil
			},
			AddressesOf: func(string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("198.51.100.7"), netip.MustParseAddr("2001:db8::7")}, nil
			},
		}, planner.Selectors{Platform: name, FormFactor: contract.FormFactorFixed})
	}
	return j, server
}

// applySSH applies the part and confirms it over SSH, as a person does.
func applySSH(t *testing.T, lab *partsLab, options ...string) {
	t.Helper()
	doc := lab.preview(t, append([]string{"ssh", "apply"}, options...)...)
	if len(doc.BlockedBy) > 0 {
		t.Fatalf("blocked by %q", doc.BlockedBy)
	}
	lab.approved(t, overSSH(), "", "ssh", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
}

// The server was off before the kit. The undo turns it off again, so a person confirms
// it at the machine.
func sshWasOff(j journey, t *testing.T) {
	t.Helper()
	lab, _ := j.lab(t)
	before := j.machine(t, lab)
	applySSH(t, lab, j.withConfig(t)...)
	lab.want(t, contract.ExitDone, "Nothing to change.", "ssh", "apply")
	lab.want(t, contract.ExitDone, "it does not let agent-01 in", "ssh", "verify")
	undo := lab.preview(t, "ssh", "revert")
	lab.approved(t, []guard.Way{guard.Console}, "", "ssh", "revert", "--apply", "--approve-plan", undo.ApprovalPhrase)
	assertMachine(t, "after the undo", j.machine(t, lab), before)
}

func TestSSHFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		mac, off bool
		units    map[string]platformtest.Unit
	}{
		"Ubuntu, never on":        {off: true, units: sshNeverOn()},
		"Ubuntu, with the socket": {units: sshOn()},
		"Ubuntu, without the socket": {units: map[string]platformtest.Unit{
			"ssh.service": {File: "enabled", Active: "active"}, "ssh.socket": {File: "disabled"},
		}},
		"Mac": {mac: true, off: true},
	} {
		wholeWay := journey.run
		if c.off {
			wholeWay = sshWasOff
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Each has a server of its own, because all run at the same time.
			for way, run := range map[string]func(journey, *testing.T){
				"whole way": wholeWay, "cut off, apply": journey.cutApply, "cut off, undo": journey.cutUndo,
			} {
				t.Run(way, func(t *testing.T) {
					t.Parallel()
					j, _ := sshJourney(c.mac, c.units)
					run(j, t)
				})
			}
		})
	}
}

// A change after which nobody, or one administrator, could no longer come in stops at
// the preview. So does one that would replace a file of a person.
func TestSSHStopsBeforeItShutsAnybodyOut(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		file, text, config, says string
	}{
		"nobody has a key":          {file: sshHomes + "admin" + sshKeys, text: "# none\n\n", config: "[ssh]\nallow_users = ['admin']\n", says: "none has a key"},
		"an unknown person":         {config: "[ssh]\nallow_users = ['admin', 'other']\n", says: "There is no account other"},
		"an administrator is left":  {config: "[ssh]\nallow_users = ['lab']\n", says: "admin is an administrator, has a key and could no longer come in"},
		"an administrator, no key":  {file: sshHomes + "admin" + sshKeys, says: "admin is an administrator without a key"},
		"an earlier file":           {file: "/etc/ssh/sshd_config.d/00-agent-fleet.conf", text: "PasswordAuthentication yes\n", says: "00-agent-fleet.conf sets passwordauthentication yes"},
		"a file of a person":        {file: sshOwnUbuntu, text: "Banner /etc/issue\n", says: sshOwnUbuntu},
		"a list of a person":        {file: "/etc/ssh/sshd_config.d/60-mine.conf", text: "AllowUsers agent-01\n", says: "60-mine.conf sets allowusers agent-01"},
		"for some connections only": {file: "/etc/ssh/sshd_config.d/60-mine.conf", text: "Match User lab\nPasswordAuthentication yes\n", says: "for some connections"},
		"a broken key":              {file: sshHomes + "admin" + sshKeys, text: "ssh-ed25519 AAAA other-device\n", says: "line 1 of " + sshHomes + "admin" + sshKeys + " is not a key"},
		"a named person is denied":  {file: "/etc/ssh/sshd_config.d/60-mine.conf", text: "DenyUsers lab\n", says: "can keep out lab"},
		"after the end of a Match":  {file: "/etc/ssh/sshd_config.d/60-mine.conf", text: "Match all\nPasswordAuthentication yes\n", says: "for some connections"},
		"another port":              {file: "/etc/ssh/sshd_config.d/60-mine.conf", text: "Port 2200\n", says: "would listen on that port too"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j, _ := sshJourney(false, sshOn())
			lab, _ := j.lab(t)
			if c.file != "" {
				writeLabFile(t, filepath.Join(lab.root, c.file), c.text)
			}
			file := filepath.Join(t.TempDir(), "config.toml")
			writeLabFile(t, file, sshLabConfig+c.config)
			before := j.machine(t, lab)
			doc := lab.preview(t, "ssh", "apply", "--config", file)
			if !strings.Contains(strings.Join(doc.BlockedBy, "\n"), c.says) {
				t.Errorf("blocked by %q, want %q", doc.BlockedBy, c.says)
			}
			assertMachine(t, "after the preview", j.machine(t, lab), before)
		})
	}
}

// The agents are refused as an option, before the part looks at the machine.
func TestSSHNeverLetsTheAgentsIn(t *testing.T) {
	t.Parallel()
	j, _ := sshJourney(false, sshOn())
	lab, _ := j.lab(t)
	before := j.machine(t, lab)
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, sshLabConfig+"[ssh]\nallow_users = ['admin', 'agent-01']\n")
	lab.want(t, contract.ExitRefused, "agent-01 is the account of the agents", "ssh", "apply", "--config", file)
	assertMachine(t, "after the refusal", j.machine(t, lab), before)
	applySSH(t, lab, j.withConfig(t)...)
	lab.want(t, contract.ExitDone, "sshd for agent-01: it does not let agent-01 in", "ssh", "verify")
	// Somebody lets them in again. verify sees it.
	writeLabFile(t, filepath.Join(lab.root, sshOwnUbuntu), "AllowUsers admin agent-01 lab\n")
	lab.want(t, contract.ExitFailed, "FAIL sshd for agent-01", "ssh", "verify")
}

// verify asks about each person and from each network, and it names no address.
func TestSSHVerifySeesWhatCountsInstead(t *testing.T) {
	t.Parallel()
	j, server := sshJourney(false, sshOn())
	lab, _ := j.lab(t)
	applySSH(t, lab, j.withConfig(t)...)
	const mine = "/etc/ssh/sshd_config.d/60-mine.conf"
	for name, c := range map[string]struct {
		about, more string // sshd says more for a connection with about in it
		text        string // of a file of a person
		says        string
	}{
		"nothing":                      {},
		"for another network":          {about: ",addr=203.0.113.", more: "passwordauthentication yes\n", says: "FAIL sshd for admin: for a connection from another network: passwordauthentication is no yes"},
		"for the private network":      {about: ",addr=198.51.100.", more: "passwordauthentication yes\n", says: "from the private network: passwordauthentication is no yes"},
		"for the private network, too": {about: ",laddr=2001:db8:", more: "passwordauthentication yes\n", says: "from the private network: passwordauthentication is no yes"},
		"for the machine itself":       {about: ",addr=127.0.0.1", more: "permitrootlogin yes\n", says: "from this machine itself: permitrootlogin is no yes"},
		"lab is denied":                {about: "user=lab,", more: "denyusers lab@192.0.2.9\n", says: "FAIL sshd for lab: for a connection from this machine itself: it can keep lab out"},
		"another way to sign in":       {about: "user=", more: "authenticationmethods any\n", says: "authenticationmethods is publickey any"},
		"another port":                 {about: "user=", more: "port 2200\n", says: "it also listens on port 2200"},
		"an address nobody asked for":  {text: "Match Address 192.0.2.77\nPasswordAuthentication yes\n", says: "FAIL other settings of sshd"},
	} {
		server.more = func(about string) string {
			if c.about == "" || !strings.Contains(about, c.about) {
				return ""
			}
			return c.more
		}
		writeLabFile(t, filepath.Join(lab.root, mine), c.text)
		code, shown := lab.run(t, "ssh", "verify")
		if want := map[bool]contract.ExitCode{true: contract.ExitDone, false: contract.ExitFailed}[c.says == ""]; code != want || !strings.Contains(shown, c.says) {
			t.Errorf("%s: verify = %d, want %d with %q\n%s", name, code, want, c.says, shown)
		}
		for _, address := range []string{"192.0.2.", "198.51.100.", "203.0.113.", "2001:db8"} {
			if strings.Contains(shown, address) {
				t.Errorf("%s: verify names an address\n%s", name, shown)
			}
		}
	}
}

// Nobody confirms, so every way in is as before. The files of a person are never
// touched, before, during and after.
func TestSSHThatNobodyConfirms(t *testing.T) {
	t.Parallel()
	for name, config := range map[string]string{
		"incoming access": sshLabConfig,
		// The server is on although the plan has no incoming access. The file of the kit
		// still decides who comes in, so the timer runs too.
		"the server is on without it": strings.Replace(sshLabConfig, "remote_access = true", "remote_access = false", 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j, _ := sshJourney(false, sshOn())
			j.config = config
			lab, _ := j.lab(t)
			before := j.machine(t, lab)
			theirs := func() (all string) {
				for _, path := range []string{"sshd_config", "sshd_config.d/50-vendor.conf"} {
					data, err := os.ReadFile(filepath.Join(lab.root, "/etc/ssh", path)) //nolint:gosec // below the test's own folder
					if err != nil {
						t.Fatal(err)
					}
					all += string(data)
				}
				return all
			}
			mine := theirs()
			doc := lab.preview(t, append([]string{"ssh", "apply"}, j.withConfig(t)...)...)
			lab.want(t, contract.ExitPersonMustAct, "waits for you", "ssh", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
			if theirs() != mine {
				t.Error("the apply changed a file of a person")
			}
			lab.timer.now += time.Hour
			lab.check(t)
			assertMachine(t, "after the time was over", j.machine(t, lab), before)
			lab.want(t, contract.ExitDone, "is not applied", "ssh", "status")
		})
	}
}

// Without an option there is no plan, and the preview says who can confirm an undo.
func TestWhatSSHSaysBeforeTheApply(t *testing.T) {
	t.Parallel()
	const atTheMachine = "it needs a person at the machine"
	for name, c := range map[string]struct {
		mac, wasOn bool
		units      map[string]platformtest.Unit
	}{
		"Ubuntu, off": {units: sshNeverOn()},
		"Ubuntu, on":  {wasOn: true, units: sshOn()},
		"Mac, off":    {mac: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j, _ := sshJourney(c.mac, c.units)
			lab, _ := j.lab(t)
			lab.want(t, contract.ExitRefused, string(ssh.KeyAllowUsers), "ssh", "apply")
			file := filepath.Join(t.TempDir(), "config.toml")
			writeLabFile(t, file, sshLabConfig)
			if _, shown := lab.run(t, "ssh", "apply", "--config", file); strings.Contains(shown, atTheMachine) == c.wasOn {
				t.Errorf("the server was on: %t, and the preview says\n%s", c.wasOn, shown)
			}
		})
	}
}

// sshd refuses the settings. Everything goes back at once, before anybody waits.
func TestSSHWithSettingsThatTheServerRefuses(t *testing.T) {
	t.Parallel()
	j, server := sshJourney(false, sshOn())
	lab, _ := j.lab(t)
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, sshLabConfig)
	before := j.machine(t, lab)
	phrase := lab.preview(t, "ssh", "apply", "--config", file).ApprovalPhrase
	server.broken = true
	if code, shown := lab.run(t, "ssh", "apply", "--apply", "--approve-plan", phrase); code == contract.ExitDone || strings.Contains(shown, "waits for you") {
		t.Errorf("the apply = %d %q", code, shown)
	}
	assertMachine(t, "after the refused settings", j.machine(t, lab), before)
}
