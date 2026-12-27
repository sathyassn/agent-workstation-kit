package firewall

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/guard/guardtest"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
)

const (
	privateName = "tailscale0"
	localName   = "enp1s0"
)

func TestOptions(t *testing.T) {
	t.Parallel()
	type options = map[contract.ConfigKey]string
	for name, tc := range map[string]struct {
		in   options
		want config
		bad  contract.ConfigKey
	}{
		"none":             {in: options{KeyRemoteAccess: "on"}, want: config{mdns: mdnsOff, sshPort: 22, remoteAccess: true}},
		"no access":        {in: options{KeyRemoteAccess: "false"}, want: config{mdns: mdnsOff, sshPort: 22}},
		"unknown access":   {in: options{KeyRemoteAccess: "no"}, bad: KeyRemoteAccess},
		"nothing said":     {in: options{}, bad: KeyRemoteAccess},
		"all":              {in: options{KeyMDNS: "on-interfaces", KeyMDNSInterfaces: "wlan0, eth0,eth0", KeySSHPort: "2222", KeyRemoteAccess: "off"}, want: config{mdns: mdnsInterfaces, interfaces: []string{"eth0", "wlan0"}, sshPort: 2222}},
		"true":             {in: options{KeyMDNS: "true", KeyRemoteAccess: "true"}, want: config{mdns: mdnsOn, sshPort: 22, remoteAccess: true}},
		"another word":     {in: options{KeyMDNS: "maybe"}, bad: KeyMDNS},
		"no names":         {in: options{KeyMDNS: "on-interfaces", KeyMDNSInterfaces: " , "}, bad: KeyMDNSInterfaces},
		"names without it": {in: options{KeyMDNS: "on", KeyMDNSInterfaces: "eth0"}, bad: KeyMDNSInterfaces},
		"an option":        {in: options{KeyMDNS: "on-interfaces", KeyMDNSInterfaces: "--force"}, bad: KeyMDNSInterfaces},
		"every name":       {in: options{KeyMDNS: "on-interfaces", KeyMDNSInterfaces: "eth+"}, bad: KeyMDNSInterfaces},
		"port 0":           {in: options{KeySSHPort: "0"}, bad: KeySSHPort},
		"port 65536":       {in: options{KeySSHPort: "65536"}, bad: KeySSHPort},
	} {
		got, err := parseConfig(tc.in)
		if tc.bad != "" {
			if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), string(tc.bad)) {
				t.Errorf("%s: %v, want an error about %s", name, err, tc.bad)
			}
			continue
		}
		if err != nil || got.mdns != tc.want.mdns || !slices.Equal(got.interfaces, tc.want.interfaces) || got.sshPort != tc.want.sshPort || got.remoteAccess != tc.want.remoteAccess {
			t.Errorf("%s: %+v, %v, want %+v", name, got, err, tc.want)
		}
	}
}

func TestAvahiFile(t *testing.T) {
	t.Parallel()
	const before = "# mine\n[server]\nuse-ipv4=yes\n#allow-interfaces=eth0\ndeny-interfaces=eth9\n\n[publish]\npublish-workstation=yes\n# end\n"
	const after = "# mine\n[server]\nuse-ipv4=yes\n#allow-interfaces=eth0\ndeny-interfaces=eth9,tailscale0\nallow-interfaces=enp1s0,wlp2s0\n\n[publish]\npublish-workstation=no\n# end\n"
	names := []string{localName, "wlp2s0"}
	got := avahiFile(before, names, privateName)
	if got != after {
		t.Errorf("file =\n%s\nwant\n%s", got, after)
	}
	if again := avahiFile(got, names, privateName); again != got {
		t.Errorf("the second time =\n%s", again)
	}
	const empty = "[server]\nallow-interfaces=enp1s0\n[publish]\npublish-workstation=no\n"
	if got := avahiFile("", names[:1], ""); got != empty {
		t.Errorf("without a file =\n%s", got)
	}
	// The end of the file stays as the person left it.
	for _, end := range []string{"", "\n", "\n\n"} {
		if got, want := avahiFile(strings.TrimSuffix(before, "\n")+end, names, privateName), strings.TrimSuffix(after, "\n")+end; got != want {
			t.Errorf("with the end %q =\n%q\nwant\n%q", end, got, want)
		}
		if got, want := avahiFile("[server]\n[publish]"+end, names[:1], ""), "[server]\nallow-interfaces=enp1s0\n[publish]\npublish-workstation=no"+end; got != want {
			t.Errorf("a new line before the end %q = %q, want %q", end, got, want)
		}
	}
}

func TestAvahiFileThatNamesAValueTwice(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		"[server]\nallow-interfaces=a\n\n[publish]\npublish-workstation=yes\npublish-workstation=no\n": "publish-workstation more than once, in the lines 5, 6",
		"[server]\ndeny-interfaces=a\n[wide]\n[server]\ndeny-interfaces=b":                             "deny-interfaces more than once, in the lines 2, 5",
		"[server]\nallow-interfaces=a\n#allow-interfaces=b\n[wide]\nallow-interfaces=c\n":              "",
		"[server]\nuse-ipv4=yes\nuse-ipv4=yes\n":                                                       "",
	} {
		if got := namedTwice(text); (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}

// Logins of the tests. The addresses are for documentation.
var (
	overPrivate = Login{Way: guard.PrivateNetworkSSH, Local: netip.MustParseAddrPort("192.0.2.7:22")}
	overLocal   = Login{Local: netip.MustParseAddrPort("198.51.100.7:22")}
	overDesktop = Login{Way: guard.RemoteDesktop, Local: netip.MustParseAddrPort("192.0.2.7:4000")}
	overScreen  = Login{Way: guard.RemoteDesktop, Local: netip.MustParseAddrPort("192.0.2.7:5900")}
	atMachine   = Login{Way: guard.Console}
)

func networkOf(a netip.Addr) (string, error) {
	switch a {
	case overPrivate.Local.Addr():
		return privateName, nil
	case overLocal.Local.Addr():
		return localName, nil
	}
	return "", nil
}

// scene is one machine and one person.
type scene struct {
	on     bool     // UFW before
	rules  []string // of UFW before
	login  Login
	lost   bool // nobody can say how the person is connected
	state  meshvpn.State
	in     map[contract.ConfigKey]string
	change func(t *testing.T, m *platformtest.UFW)
}

// folder is a temporary folder without a link in its path. The record needs that.
func folder(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func (s scene) unit(t *testing.T) (*managed.Unit, *platformtest.UFW) {
	t.Helper()
	m, err := platformtest.NewUFW(folder(t), s.on, s.rules...)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.AddCards(localName, "wlp2s0"); err != nil {
		t.Fatal(err)
	}
	if s.change != nil {
		s.change(t, m)
	}
	if s.state == "" {
		s.state = meshvpn.Up
	}
	u, err := New(Options{
		OS: platform.Linux, Host: m.Host(), Dir: "/record", Guard: &guardtest.Timer{}, InterfaceOf: networkOf,
		Login: func(context.Context) (Login, error) {
			if s.lost {
				return Login{}, ErrNoLogin
			}
			return s.login, nil
		},
		PrivateNetwork: func(context.Context) (meshvpn.Network, error) {
			n := meshvpn.Network{State: s.state}
			if s.state == meshvpn.Up {
				n.Interface = privateName
			}
			return n, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return u, m
}

// withAccess are the options in on a machine that takes incoming access, unless they
// say something else.
func withAccess(in map[contract.ConfigKey]string) contract.Inputs {
	out := map[contract.ConfigKey]string{KeyRemoteAccess: "on"}
	maps.Copy(out, in)
	return contract.Inputs{Config: out}
}

func (s scene) preview(t *testing.T) (plan contract.Plan, notes string, ways []guard.Way) {
	t.Helper()
	u, m := s.unit(t)
	in := withAccess(s.in)
	plan, err := u.Plan(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := u.PlanNotes(plan)
	if err != nil {
		t.Fatal(err)
	}
	if ways, err = u.Ways(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if got := m.Changes(); len(got) != 0 {
		t.Errorf("the preview ran %q", got)
	}
	notes = strings.Join(lines, "\n")
	for _, address := range []string{"192.0.2.", "198.51.100.", "2001:db8"} {
		if strings.Contains(notes+strings.Join(plan.BlockedBy, "\n"), address) {
			t.Errorf("the preview names an address:\n%s\n%q", notes, plan.BlockedBy)
		}
	}
	return plan, notes, ways
}

// settings are the targets that the plan changes, in its order.
func settings(p contract.Plan) []string {
	var out []string
	for _, ch := range p.Changes {
		if name, ok := strings.CutPrefix(ch.Target, "ufw:"); ok && ch.Action != contract.ActionNone {
			out = append(out, name)
		}
	}
	return out
}

func TestThePreviewNamesYourConnection(t *testing.T) {
	t.Parallel()
	const sshRule, localRule, desktopRule = "ufw.rule:tailscale0:22/tcp", "ufw.rule:enp1s0:22/tcp", "ufw.rule:tailscale0:4000/tcp"
	ssh, console := []guard.Way{guard.PrivateNetworkSSH}, []guard.Way{guard.Console}
	for name, tc := range map[string]struct {
		scene
		first []string // the first changes
		says  string
		ways  []guard.Way
	}{
		"over the private network": {scene{login: overPrivate}, []string{sshRule}, "over SSH, port 22, over the private network (tailscale0). The rule for this comes first", ssh},
		"with a remote desktop":    {scene{login: overDesktop}, []string{desktopRule, sshRule}, "over the remote desktop, port 4000", ssh},
		"over a local network":     {scene{login: overLocal}, []string{localRule, sshRule}, "over the network of enp1s0. The rule for this comes first", ssh},
		"your own rule for it":     {scene{login: overLocal, rules: []string{"allow 22/tcp"}}, []string{sshRule}, "Your own rule lets that in and stays: allow 22/tcp", ssh},
		"the firewall is on":       {scene{login: overLocal, on: true}, []string{sshRule}, "closes nothing that is open now", ssh},
		"at the machine":           {scene{login: atMachine}, []string{sshRule}, "You are at the machine itself", ssh},
		"another port":             {scene{login: overPrivate, in: map[contract.ConfigKey]string{KeySSHPort: "2222"}}, []string{sshRule, "ufw.rule:tailscale0:2222/tcp"}, "port 22", ssh},
		"without the SSH server": {scene{login: atMachine, change: func(_ *testing.T, m *platformtest.UFW) {
			m.SetUnit("ssh.socket", platformtest.FakeUnit{File: "disabled"})
		}}, []string{sshRule}, "a new login at the machine itself", console},
		"no incoming access": {scene{login: atMachine, in: map[contract.ConfigKey]string{KeyRemoteAccess: "off"}}, nil, "You are at the machine itself", console},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plan, notes, ways := tc.preview(t)
			got := settings(plan)
			if len(plan.BlockedBy) != 0 || len(got) < len(tc.first) || !strings.Contains(notes, tc.says) || !slices.Equal(ways, tc.ways) {
				t.Fatalf("blocked %q, changes %q, ways %q, notes\n%s", plan.BlockedBy, got, ways, notes)
			}
			if name == "no incoming access" {
				// UFW is off, so it is turned on, and no rule opens anything.
				if slices.ContainsFunc(got, func(key string) bool { return strings.HasPrefix(key, "ufw.rule:") }) || !slices.Contains(got, "ufw.on") {
					t.Errorf("changes = %q", got)
				}
				return
			}
			if !slices.Equal(got[:len(tc.first)], tc.first) {
				t.Errorf("changes = %q, want %q first", got, tc.first)
			}
		})
	}
}

func TestWhatStopsTheFirewall(t *testing.T) {
	t.Parallel()
	const own = "allow in on tailscale0 to any port 22 proto tcp"
	mdns := func(mode, names string) map[contract.ConfigKey]string {
		return map[contract.ConfigKey]string{KeyMDNS: mode, KeyMDNSInterfaces: names}
	}
	avahi := func(service, socket string) func(*testing.T, *platformtest.UFW) {
		return func(_ *testing.T, m *platformtest.UFW) {
			m.SetUnit("avahi-daemon.service", platformtest.FakeUnit{File: service})
			m.SetUnit("avahi-daemon.socket", platformtest.FakeUnit{File: socket})
		}
	}
	remove := func(path string) func(*testing.T, *platformtest.UFW) {
		return func(t *testing.T, m *platformtest.UFW) {
			t.Helper()
			if err := os.Remove(filepath.Join(m.Root, path)); err != nil {
				t.Fatal(err)
			}
		}
	}
	replace := func(path, old, text string) func(*testing.T, *platformtest.UFW) {
		return func(t *testing.T, m *platformtest.UFW) {
			t.Helper()
			name := filepath.Join(m.Root, path)
			if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(name) //nolint:gosec // below the test's own folder
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if old != "" {
				text = strings.Replace(string(data), old, text, 1)
			}
			if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	withoutIPv6 := func(addresses string) func(*testing.T, *platformtest.UFW) {
		return func(t *testing.T, m *platformtest.UFW) {
			t.Helper()
			replace("/etc/default/ufw", "IPV6=yes", "IPV6=no")(t, m)
			replace("/proc/net/if_inet6", "", addresses)(t, m)
		}
	}
	const (
		getsAhead = "the rule of the kit would come before it"
		loopback  = "00000000000000000000000000000001 01 80 10 80       lo\n"
		onCard    = "20010db8000000000000000000000007 02 40 00 80   enp1s0\n"
	)
	for name, tc := range map[string]struct {
		scene
		blocks string // "" is not blocked
	}{
		"nobody knows how you came":   {scene{lost: true}, "cannot tell how you are connected"},
		"an address of nobody":        {scene{login: Login{Local: netip.MustParseAddrPort("203.0.113.9:22")}}, "cannot tell how you are connected"},
		"from the machine to itself":  {scene{login: Login{Local: netip.MustParseAddrPort("[::1]:22")}}, "cannot tell how you are connected"},
		"unknown, and nothing closes": {scene{lost: true, on: true}, ""},
		"unknown, and a rule goes":    {scene{lost: true, on: true, rules: []string{"allow in on enp1s0 to any port 22 proto tcp comment 'agent-workstation-kit'"}}, "cannot tell how you are connected"},
		"no private network":          {scene{login: atMachine, state: meshvpn.NeedsSignIn}, "nobody signed this machine in to the private network yet"},
		"connected without access":    {scene{login: overPrivate, in: map[contract.ConfigKey]string{KeyRemoteAccess: "off"}}, "takes no incoming access"},
		"no UFW":                      {scene{login: atMachine, change: remove("/usr/sbin/ufw")}, "Apply the part packages first"},
		"on, and not loaded":          {scene{login: atMachine, on: true, change: func(_ *testing.T, m *platformtest.UFW) { m.SetLoaded(false) }}, "sudo ufw disable"},
		"ufw does not start": {scene{login: atMachine, change: func(_ *testing.T, m *platformtest.UFW) {
			m.SetUnit("ufw.service", platformtest.FakeUnit{File: "masked"})
		}}, "sudo systemctl unmask ufw"},
		"your rule against it":        {scene{login: atMachine, rules: []string{"deny in on tailscale0 to any port 22 proto tcp"}}, "sudo ufw delete deny in on tailscale0 to any port 22 proto tcp"},
		"your rule comes too late":    {scene{login: atMachine, rules: []string{"deny 22", own}}, "an earlier one can stop it: deny 22"},
		"your rule is enough":         {scene{login: atMachine, rules: []string{own}}, ""},
		"a wider rule against it":     {scene{login: atMachine, rules: []string{"deny 22"}}, "your rule `deny 22` keeps some or all of this out, and " + getsAhead},
		"a range against it":          {scene{login: atMachine, rules: []string{"reject 20:30/tcp"}}, getsAhead},
		"the whole network is out":    {scene{login: atMachine, rules: []string{"deny in on tailscale0"}}, "sudo ufw prepend allow in on tailscale0 to any port 22 proto tcp"},
		"one address is out":          {scene{login: atMachine, rules: []string{"deny from 192.0.2.5"}}, "`deny from (an address)` keeps some"},
		"a rule against mDNS":         {scene{login: atMachine, rules: []string{"deny 5353"}, in: mdns("on-interfaces", localName)}, getsAhead},
		"let in before it is denied":  {scene{login: atMachine, rules: []string{"allow 22/tcp", "deny 22"}}, ""},
		"another port is denied":      {scene{login: atMachine, rules: []string{"deny 25/tcp", "deny in on enp1s0", "route deny in on tailscale0", "deny out 22/tcp"}}, ""},
		"denied behind the kit":       {scene{login: atMachine, on: true, rules: []string{own + " comment 'agent-workstation-kit'", "deny 22"}}, ""},
		"IPv6 is left out":            {scene{login: atMachine, change: withoutIPv6(loopback + onCard)}, "Set IPV6=yes in that file first"},
		"IPv6 without an address":     {scene{login: atMachine, change: withoutIPv6(loopback)}, ""},
		"a value of Avahi twice":      {scene{login: atMachine, in: mdns("on", ""), change: replace("/etc/avahi/avahi-daemon.conf", "", "[server]\nallow-interfaces=a\nallow-interfaces=b\n")}, "names allow-interfaces more than once, in the lines 2, 3"},
		"mDNS on no card":             {scene{login: atMachine, in: mdns("on-interfaces", "eth7")}, "no such network card. It has: enp1s0, wlp2s0"},
		"mDNS on the private network": {scene{login: atMachine, in: mdns("on-interfaces", privateName)}, "keeps mDNS off it"},
		"mDNS without Avahi":          {scene{login: atMachine, in: mdns("on", ""), change: remove("/usr/sbin/avahi-daemon")}, "Install the package avahi-daemon"},
		"mDNS off without Avahi":      {scene{login: atMachine, change: remove("/usr/sbin/avahi-daemon")}, ""},
		"half of Avahi":               {scene{login: atMachine, change: avahi("disabled", "enabled")}, "disable --now avahi-daemon.service avahi-daemon.socket"},
		"Avahi is masked":             {scene{login: atMachine, change: avahi("masked", "masked")}, ""},
		"mDNS and a masked Avahi":     {scene{login: atMachine, in: mdns("on", ""), change: avahi("masked", "masked")}, "unmask avahi-daemon.service"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plan, notes, _ := tc.preview(t)
			text := strings.Join(plan.BlockedBy, "|")
			if (tc.blocks == "") != (text == "") || !strings.Contains(text, tc.blocks) || len(plan.BlockedBy) > 1 {
				t.Errorf("blocked by %q, want one with %q; notes\n%s", plan.BlockedBy, tc.blocks, notes)
			}
			for only, says := range map[string]string{
				"IPv6 without an address": "wskit cannot say what comes in over IPv6. This machine has no address",
				"denied behind the kit":   "your rule `deny 22` comes after the rule of the kit",
				"your rule is enough":     "The kit counts on your own rules above",
			} {
				if strings.Contains(notes, says) != (name == only) {
					t.Errorf("the notes say %q: %t\n%s", says, name != only, notes)
				}
			}
		})
	}
}

func TestThePreviewListsYourRules(t *testing.T) {
	t.Parallel()
	_, notes, _ := scene{login: overPrivate, rules: []string{
		"allow 8080/tcp comment 'a name'", "allow from 192.0.2.9", "deny in on enp1s0 to any port 25 proto tcp",
	}}.preview(t)
	for _, want := range []string{
		"These rules are not from the kit, and they stay:", "  allow 8080/tcp (lets in from every network)", "  allow from (an address)\n",
		"  deny in on enp1s0 to any port 25 proto tcp", "lets in everything on tailscale0", "Printers and screens are no longer found",
	} {
		if !strings.Contains(notes+"\n", want) {
			t.Errorf("the preview does not say %q:\n%s", want, notes)
		}
	}
	if strings.Contains(notes, "a name") {
		t.Errorf("the preview has the comment of a person:\n%s", notes)
	}
}

// UFW was on before the kit and let no SSH in, so the undo closes it again and a person
// confirms at the machine.
func TestWaysOfTheUndo(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		scene
		want []guard.Way
	}{
		"off before":              {scene{login: overPrivate}, nil},
		"on, and SSH closed":      {scene{login: atMachine, on: true}, []guard.Way{guard.Console}},
		"on, and SSH open before": {scene{login: atMachine, on: true, rules: []string{"allow 22/tcp"}}, nil},
	} {
		u, m := tc.unit(t)
		p := &part{o: Options{
			OS: platform.Linux, Host: m.Host(), InterfaceOf: networkOf,
			Login: func(context.Context) (Login, error) { return tc.login, nil },
			PrivateNetwork: func(context.Context) (meshvpn.Network, error) {
				return meshvpn.Network{State: meshvpn.Up, Interface: privateName}, nil
			},
		}, unit: u}
		p.ufw.Host = m.Host()
		w, err := p.want(t.Context(), withAccess(nil))
		if err != nil || !slices.Equal(w.UndoWays, tc.want) {
			t.Errorf("%s: %q, %v, want %q", name, w.UndoWays, err, tc.want)
		}
	}
}

func TestTheFirewallOfAMac(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(m *platformtest.AppFirewall)
		login  Login
		lost   bool
		off    bool // no incoming access
		blocks string
		says   string
		atMac  bool // a person confirms at the Mac
	}{
		"over Screen Sharing": {login: overScreen, says: "over the remote desktop, port 5900. The firewall lets Screen Sharing in"},
		"a rule against Screen Sharing": {
			login: overScreen, change: func(m *platformtest.AppFirewall) { m.ScreenSharing = "blocked." },
			blocks: "--unblockapp /System/Library/CoreServices/RemoteManagement/screensharingd",
		},
		"nobody can tell about Screen Sharing": {
			login: overScreen, change: func(m *platformtest.AppFirewall) { m.ScreenSharing = "somehow." },
			says: "wskit cannot tell whether the firewall lets that program in", atMac: true,
		},
		"another remote desktop": {login: overDesktop, says: "confirm the change with a new login at the Mac itself", atMac: true},
		"over Screen Sharing, and on": {
			login: overScreen, change: func(m *platformtest.AppFirewall) { m.Set("globalstate", true) }, says: "The firewall is on already",
		},
		"over SSH":               {login: overPrivate, says: "You are connected over SSH, port 22. The firewall lets that program in"},
		"at the Mac":             {login: atMachine, says: "stays reachable from every network"},
		"unknown":                {lost: true, blocks: "cannot tell how you are connected"},
		"unknown, and on":        {lost: true, change: func(m *platformtest.AppFirewall) { m.Set("globalstate", true) }},
		"block all":              {login: atMachine, change: func(m *platformtest.AppFirewall) { m.Set("blockall", true) }, blocks: "--setblockall off"},
		"a rule against SSH":     {login: atMachine, change: func(m *platformtest.AppFirewall) { m.SSHBlocked = true }, blocks: "--unblockapp"},
		"built-in programs out":  {login: atMachine, change: func(m *platformtest.AppFirewall) { m.Set("allowsigned", false) }, blocks: "--setallowsigned on"},
		"no access, over SSH":    {login: overPrivate, off: true, blocks: "takes no incoming access"},
		"no access, all blocked": {login: atMachine, off: true, change: func(m *platformtest.AppFirewall) { m.Set("blockall", true) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := platformtest.NewAppFirewall(true)
			if tc.change != nil {
				tc.change(m)
			}
			u, err := New(Options{
				OS: platform.Darwin, Host: m.Host(folder(t)), Dir: "/record", Guard: &guardtest.Timer{}, InterfaceOf: networkOf,
				Login: func(context.Context) (Login, error) {
					if tc.lost {
						return Login{}, ErrNoLogin
					}
					return tc.login, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			in := contract.Inputs{Config: map[contract.ConfigKey]string{KeyRemoteAccess: map[bool]string{true: "off", false: "on"}[tc.off]}}
			plan, err := u.Plan(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			notes, err := u.PlanNotes(plan)
			if err != nil {
				t.Fatal(err)
			}
			text, said := strings.Join(plan.BlockedBy, "|"), strings.Join(notes, "\n")
			if (tc.blocks == "") != (text == "") || !strings.Contains(text, tc.blocks) || !strings.Contains(said, tc.says) || strings.Contains(said, "192.0.2") {
				t.Errorf("blocked by %q, want one with %q; notes\n%s\nwant %q", text, tc.blocks, said, tc.says)
			}
			ways, err := u.Ways(t.Context(), in)
			if want := map[bool]guard.Way{true: guard.Console, false: guard.PrivateNetworkSSH}[tc.off || tc.atMac]; err != nil || !slices.Equal(ways, []guard.Way{want}) {
				t.Errorf("ways = %q, %v, want %q", ways, err, want)
			}
			if got := m.Changes(); len(got) != 0 {
				t.Errorf("the preview ran %q", got)
			}
		})
	}
}
