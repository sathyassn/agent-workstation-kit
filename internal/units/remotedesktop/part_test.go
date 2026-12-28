package remotedesktop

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
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/guard/guardtest"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
)

// The server of these tests is a stand-in: files, a package and a service, and nothing
// that takes a connection.

const (
	privateName = "tailscale0"
	kitRule     = "ufw.rule:tailscale0:4000/tcp"
	serverFile  = "/usr/NX/etc/server.cfg"
)

type options = map[contract.ConfigKey]string

func TestOptions(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{"": true, "on": true, "true": true, "off": false, " false ": false} {
		if got, err := privacy(options{KeyPrivacy: text}); err != nil || got != want {
			t.Errorf("%q: %t, %v, want %t", text, got, err, want)
		}
	}
	err := CheckOptions(contract.Inputs{Config: options{KeyPrivacy: "maybe"}})
	if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), string(KeyPrivacy)) {
		t.Errorf("another word: %v", err)
	}
}

func TestLinesOfTheServer(t *testing.T) {
	t.Parallel()
	const after = `# Specify the TCP port where the NoMachine service is listening.
#NXTCPPort 4000
EnableUPnP none
#EnableLocalNetworkBroadcast 1
ProxyServer 192.0.2.50
EnableFirewallConfiguration 0
EnableLocalNetworkBroadcast 0
EnableLockScreen 1
`
	got := set(platformtest.NoMachineServer, ofServer(true)...)
	if got != after {
		t.Errorf("server.cfg =\n%s\nwant\n%s", got, after)
	}
	if again := set(got, ofServer(true)...); again != got {
		t.Errorf("the second time =\n%s", again)
	}
	if got := set("", ofNode(false)...); got != "EnableScreenBlanking 0\n" {
		t.Errorf("node.cfg = %q", got)
	}
}

// scene is one Ubuntu machine and one person.
type scene struct {
	off      bool // the firewall
	rules    []string
	noServer bool
	stopped  bool
	login    firewall.Login // the machine itself when it is empty
	state    meshvpn.State  // up when it is empty
	in       options
	change   func(t *testing.T, m *platformtest.UFW)
}

func (s scene) unit(t *testing.T) (*managed.Unit, *platformtest.UFW, Options) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m, err := platformtest.NewUFW(dir, !s.off, s.rules...)
	if err != nil {
		t.Fatal(err)
	}
	if !s.noServer {
		if err := m.AddNoMachine(!s.stopped); err != nil {
			t.Fatal(err)
		}
	}
	if s.change != nil {
		s.change(t, m)
	}
	network := meshvpn.Network{State: s.state}
	if s.state == "" {
		network = meshvpn.Network{State: meshvpn.Up, Interface: privateName}
	}
	if s.login.Way == "" {
		s.login.Way = guard.Console
	}
	o := Options{
		OS: platform.Linux, Host: m.Host(), Dir: "/record", Guard: &guardtest.Timer{},
		Login:          func(context.Context) (firewall.Login, error) { return s.login, nil },
		PrivateNetwork: func(context.Context) (meshvpn.Network, error) { return network, nil },
	}
	u, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return u, m, o
}

// replace changes a file of the machine.
func replace(path, old, text string) func(*testing.T, *platformtest.UFW) {
	return func(t *testing.T, m *platformtest.UFW) {
		t.Helper()
		name := filepath.Join(m.Root, path)
		data, err := os.ReadFile(name) //nolint:gosec // below the test's own folder
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(strings.Replace(string(data), old, text, 1)), 0o600); err != nil { //nolint:gosec // below the test's own folder
			t.Fatal(err)
		}
	}
}

// withAccess are the options in on a machine that takes incoming access, unless they
// say something else.
func withAccess(in options) contract.Inputs {
	out := options{KeyRemoteAccess: "on"}
	maps.Copy(out, in)
	return contract.Inputs{Config: out}
}

func (s scene) preview(t *testing.T) (plan contract.Plan, notes string) {
	t.Helper()
	u, m, _ := s.unit(t)
	plan, err := u.Plan(t.Context(), withAccess(s.in))
	if err != nil {
		t.Fatal(err)
	}
	lines, err := u.PlanNotes(plan)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Changes(); len(got) != 0 {
		t.Errorf("the preview ran %q", got)
	}
	notes = strings.Join(lines, "\n")
	if strings.Contains(notes+strings.Join(plan.BlockedBy, "\n"), "192.0.2.") {
		t.Errorf("the preview names an address:\n%s\n%q", notes, plan.BlockedBy)
	}
	return plan, notes
}

// Without a server the part says so and names the page of the maker. That is neither an
// error nor done.
func TestWithoutAServer(t *testing.T) {
	t.Parallel()
	s := scene{noServer: true, off: true} // the firewall does not matter then
	plan, _ := s.preview(t)
	if plan.Outcome == nil || *plan.Outcome != contract.OutcomeSkipped || !slices.Equal(plan.BlockedBy, []string{NotSetUp}) {
		t.Errorf("outcome %v, reason %q", plan.Outcome, plan.BlockedBy)
	}
	for _, want := range []string{"is not set up", "The kit does not install one", MakerPage} {
		if !strings.Contains(NotSetUp, want) {
			t.Errorf("the reason does not say %q: %s", want, NotSetUp)
		}
	}
	_, _, o := s.unit(t)
	if installed, text, err := Found(t.Context(), o); installed || text != NotSetUp || err != nil {
		t.Errorf("Found = %t, %q, %v", installed, text, err)
	}
	o.OS = platform.Darwin
	if installed, text, err := Found(t.Context(), o); installed || !strings.Contains(text, "Screen Sharing") || err != nil {
		t.Errorf("on a Mac Found = %t, %q, %v", installed, text, err)
	}
	u, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	if plan, err := u.Plan(t.Context(), contract.Inputs{}); err != nil || plan.Outcome == nil || *plan.Outcome != contract.OutcomeSkipped {
		t.Errorf("the plan of a Mac = %+v, %v", plan, err)
	}
}

func TestWhatStopsTheRemoteDesktop(t *testing.T) {
	t.Parallel()
	const own = "allow in on tailscale0 to any port 4000 proto tcp"
	unloaded := func(_ *testing.T, m *platformtest.UFW) { m.SetLoaded(false) }
	unit := func(name string, u platformtest.FakeUnit) func(*testing.T, *platformtest.UFW) {
		return func(t *testing.T, m *platformtest.UFW) {
			t.Helper()
			if name == "" { // the program is there, and systemd does not know it
				for path, text := range map[string]string{"/etc/NX/nxserver": "a program\n", serverFile: "", "/usr/NX/etc/node.cfg": ""} {
					full := filepath.Join(m.Root, path)
					if err := errors.Join(os.MkdirAll(filepath.Dir(full), 0o700), os.WriteFile(full, []byte(text), 0o600)); err != nil {
						t.Fatal(err)
					}
				}
				return
			}
			m.SetUnit(name, u)
		}
	}
	for name, tc := range map[string]struct {
		scene
		blocks string // "" is not blocked
	}{
		"nothing":                     {scene{}, ""},
		"the firewall is off":         {scene{off: true}, "wskit firewall apply"},
		"the firewall is not loaded":  {scene{change: unloaded}, "The firewall is not active"},
		"the firewall lets all in":    {scene{change: replace("/etc/default/ufw", `INPUT_POLICY="DROP"`, `INPUT_POLICY="ACCEPT"`)}, "The firewall is not active"},
		"no incoming access":          {scene{in: options{KeyRemoteAccess: "off"}}, "remote_access = true"},
		"incoming access is false":    {scene{in: options{KeyRemoteAccess: "false"}}, "takes no incoming access"},
		"incoming access is no":       {scene{in: options{KeyRemoteAccess: "no"}}, "nobody says whether this machine takes incoming access"},
		"incoming access is 0":        {scene{in: options{KeyRemoteAccess: "0"}}, "nobody says whether this machine takes incoming access"},
		"incoming access is empty":    {scene{in: options{KeyRemoteAccess: ""}}, "nobody says whether this machine takes incoming access"},
		"no private network":          {scene{state: meshvpn.NeedsSignIn}, "nobody signed this machine in to the private network yet"},
		"over the remote desktop":     {scene{login: firewall.Login{Way: guard.RemoteDesktop, Local: netip.MustParseAddrPort("192.0.2.7:4000")}}, "over the remote desktop"},
		"the server is stopped":       {scene{stopped: true}, "sudo systemctl start nxserver.service"},
		"the server is masked":        {scene{change: unit("nxserver.service", platformtest.FakeUnit{File: "masked"})}, "sudo systemctl unmask nxserver.service"},
		"an unknown service":          {scene{noServer: true, change: unit("", platformtest.FakeUnit{})}, "systemd does not know the service"},
		"your rule against it":        {scene{rules: []string{"deny in on tailscale0 to any port 4000 proto tcp"}}, "sudo ufw delete deny in on tailscale0"},
		"a wider rule against it":     {scene{rules: []string{"deny 4000"}}, "`deny 4000` keeps some or all of the remote desktop out"},
		"a rule against one address":  {scene{rules: []string{"deny in on tailscale0 from 192.0.2.9 to any port 4000 proto tcp"}}, "keeps some or all of the remote desktop out"},
		"a rule against the network":  {scene{rules: []string{"deny in on tailscale0"}}, "`deny in on tailscale0` keeps some or all of the remote desktop out"},
		"every port elsewhere":        {scene{rules: []string{"allow in on enp1s0"}}, "lets in every port, so it opens the remote desktop on other networks too: allow in on enp1s0"},
		"every port for one address":  {scene{rules: []string{"allow from 192.0.2.9"}}, "lets in every port, so it opens the remote desktop on other networks too: allow from (an address)"},
		"every port on this network":  {scene{rules: []string{"allow in on tailscale0"}}, ""},
		"every port of the machine":   {scene{rules: []string{"allow in on lo"}}, ""},
		"every port of UDP elsewhere": {scene{rules: []string{"allow in on enp1s0 to any proto udp"}}, ""},
		"your rule comes too late":    {scene{rules: []string{"deny 4000", own}}, "an earlier one can stop it: deny 4000"},
		"your limit":                  {scene{rules: []string{"limit in on tailscale0 to any port 4000"}}, "`limit in on tailscale0 to any port 4000` keeps some or all of the remote desktop out"},
		// As in the part firewall: your limit is your choice and keeps counting (A11).
		"your limit before your rule": {scene{rules: []string{"limit in on tailscale0 to any port 4000", own}}, ""},
		// The allow came while UFW left IPv6 out, so only IPv4 has it.
		"an IPv6 deny behind an IPv4 allow": {scene{change: func(_ *testing.T, m *platformtest.UFW) {
			m.SetFamilyRules([]string{"allow in on tailscale0 to any port 4000", "deny 4000/tcp"}, []string{"deny 4000/tcp"})
		}}, "`deny 4000/tcp` keeps some or all of the remote desktop out"},
		"your rule is enough": {scene{rules: []string{own}}, ""},
		// Your own limit for exactly this is your choice (A11).
		"your own limit": {scene{rules: []string{"limit in on tailscale0 to any port 4000 proto tcp"}}, ""},
		// Your rule came while UFW left IPv6 out, so only IPv4 has it (A12).
		"your rule only for IPv4": {scene{change: func(_ *testing.T, m *platformtest.UFW) {
			m.SetFamilyRules([]string{own}, nil)
		}}, "for one address family only"},
		"open for every network":      {scene{rules: []string{"allow 4000/tcp"}}, "sudo ufw delete allow 4000/tcp"},
		"open for another network":    {scene{rules: []string{"allow in on enp1s0 to any port 4000 proto tcp"}}, "opens the remote desktop on other networks too"},
		"open by the part firewall":   {scene{rules: []string{"allow in on enp1s0 to any port 4000 proto tcp comment 'agent-workstation-kit'"}}, "wskit firewall apply"},
		"a rule against it elsewhere": {scene{rules: []string{"deny in on enp1s0 to any port 4000 proto tcp"}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plan, notes := tc.preview(t)
			text := strings.Join(plan.BlockedBy, "|")
			if (tc.blocks == "") != (text == "") || !strings.Contains(text, tc.blocks) || len(plan.BlockedBy) > 1 {
				t.Errorf("blocked by %q, want one with %q; notes\n%s", plan.BlockedBy, tc.blocks, notes)
			}
		})
	}
}

func TestThePreviewShowsTheServer(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		scene
		rule string // the target of the rule that the kit writes, or ""
		says []string
		not  string
	}{
		"as it comes": {scene{}, kitRule, []string{
			"NoMachine on this machine: nomachine-example 10.0.0-1, port 4000, it runs", "every connection to the remote desktop ends",
			"Do not count on UFW", "wskit does not check your licence", "NoMachine cannot do that in a virtual machine",
		}, ""},
		"without privacy": {scene{in: options{KeyPrivacy: "off"}}, kitRule, []string{"it runs"}, "goes dark"},
		"another port": {
			scene{change: replace(serverFile, "#NXTCPPort 4000", "NXTCPPort 4100")}, "ufw.rule:tailscale0:4100/tcp",
			[]string{"port 4100, it runs"}, "",
		},
		"your own rule": {scene{rules: []string{"allow in on tailscale0 to any port 4000 proto tcp"}}, "", []string{"Your own rule lets the remote desktop in already"}, ""},
		"your rule behind your limit": {
			scene{rules: []string{"limit in on tailscale0 to any port 4000", "allow in on tailscale0 to any port 4000 proto tcp"}}, "",
			[]string{"Your own rule lets the remote desktop in already", "your limit `limit in on tailscale0 to any port 4000` comes before it and keeps counting"}, "right order",
		}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plan, notes := tc.preview(t)
			var rule string
			for _, ch := range plan.Changes {
				if key, ok := strings.CutPrefix(ch.Target, "ufw:"); ok && ch.Action != contract.ActionNone {
					rule += key
				}
			}
			if rule != tc.rule || len(plan.BlockedBy) != 0 {
				t.Errorf("rule %q, want %q; blocked by %q", rule, tc.rule, plan.BlockedBy)
			}
			for _, want := range tc.says {
				if !strings.Contains(notes, want) {
					t.Errorf("the preview does not say %q:\n%s", want, notes)
				}
			}
			if tc.not != "" && strings.Contains(notes, tc.not) {
				t.Errorf("the preview says %q:\n%s", tc.not, notes)
			}
		})
	}
}

// The check finds a rule that somebody wrote after the apply.
func TestTheCheckSeesTheOtherNetworks(t *testing.T) {
	t.Parallel()
	for rule, wrong := range map[string]bool{
		"allow in on enp1s0": true, "allow from 192.0.2.9": true, "allow 4000/tcp": true, "allow in on tailscale0": false, "allow in on lo": false,
	} {
		_, m, o := scene{rules: []string{rule}}.unit(t)
		p := &part{o: o}
		p.ufw.Host, p.nx.Host = m.Host(), m.Host()
		checks, err := p.check(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		found := slices.ContainsFunc(checks, func(c contract.CheckResult) bool { return c.Name == "Other networks" && !c.OK })
		if found != wrong {
			t.Errorf("%s: the check reports another network = %t, want %t: %+v", rule, found, wrong, checks)
		}
	}
}

// The check looks at what the system does now with what no rule lets in (A09). Without
// an answer it says so, and the firewall does not pass.
func TestTheCheckReadsTheLoadedFirewall(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		loaded string
		fail   bool
		says   string // "" passes
	}{
		"as the file":           {},
		"loaded allow":          {loaded: "ACCEPT", says: "sudo ufw reload"},
		"iptables says nothing": {fail: true, says: "cannot tell"},
	} {
		_, m, o := scene{}.unit(t)
		m.SetLoadedInput(tc.loaded, tc.fail)
		p := &part{o: o}
		p.ufw.Host, p.nx.Host = m.Host(), m.Host()
		checks, err := p.check(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(checks, func(c contract.CheckResult) bool { return c.Name == "Firewall" })
		if i < 0 || checks[i].OK != (tc.says == "") || !strings.Contains(checks[i].Detail, tc.says) {
			t.Errorf("%s: checks = %+v, want %q", name, checks, tc.says)
		}
	}
}

// The check looks at whether the server that runs started after the last change of its
// files (A32). When systemd does not say when it started, the check does not pass.
func TestTheCheckSeesOldSettings(t *testing.T) {
	t.Parallel()
	second := time.Now().Add(-time.Minute).Truncate(time.Second)
	for name, tc := range map[string]struct {
		unit    platformtest.FakeUnit
		changed time.Time // when the files changed last; zero is when the test wrote them
		says    string    // "" passes
	}{
		"started after the change":  {platformtest.FakeUnit{File: "enabled", Active: true}, time.Time{}, ""},
		"started before the change": {platformtest.FakeUnit{File: "enabled", Active: true, Started: time.Now().Add(-time.Hour)}, time.Time{}, "sudo systemctl restart nxserver.service"},
		"systemd says no time":      {platformtest.FakeUnit{File: "enabled", Active: true, StartUnknown: true}, time.Time{}, "cannot tell"},
		// A32: either can have come first, so it is no proof.
		"changed in the second of the start": {
			platformtest.FakeUnit{File: "enabled", Active: true, Started: second}, second.Add(500 * time.Millisecond), "cannot tell whether the server uses its settings",
		},
	} {
		_, m, o := scene{}.unit(t)
		m.SetUnit("nxserver.service", tc.unit)
		if !tc.changed.IsZero() {
			for _, file := range []string{"/usr/NX/etc/server.cfg", "/usr/NX/etc/node.cfg"} {
				if err := os.Chtimes(filepath.Join(m.Root, file), tc.changed, tc.changed); err != nil {
					t.Fatal(err)
				}
			}
		}
		p := &part{o: o}
		p.ufw.Host, p.nx.Host = m.Host(), m.Host()
		checks, err := p.check(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(checks, func(c contract.CheckResult) bool { return c.Name == "Settings of the server" })
		if i < 0 || checks[i].OK != (tc.says == "") || !strings.Contains(checks[i].Detail, tc.says) {
			t.Errorf("%s: checks = %+v, want %q", name, checks, tc.says)
		}
	}
}

// A port that is not a number stops the part with an error that does not quote the file.
func TestAFileThatNobodyUnderstands(t *testing.T) {
	t.Parallel()
	u, _, _ := scene{change: replace(serverFile, "#NXTCPPort 4000", "NXTCPPort 192.0.2.50")}.unit(t)
	if _, err := u.Plan(t.Context(), contract.Inputs{}); err == nil || !strings.Contains(err.Error(), "NXTCPPort is not a port") || strings.Contains(err.Error(), "192.0.2") {
		t.Errorf("plan = %v", err)
	}
}

// The undo closes the port again, so nobody could confirm it over the remote desktop.
// With an earlier rule of a person the port stays open.
func TestWaysOfTheUndo(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		rules []string
		want  []guard.Way
	}{
		"no rule before":   {nil, []guard.Way{guard.Console}},
		"open before":      {[]string{"allow in on tailscale0"}, nil},
		"closed before it": {[]string{"deny in on tailscale0", "allow in on tailscale0"}, []guard.Way{guard.Console}},
	} {
		_, m, o := scene{rules: tc.rules}.unit(t)
		p := &part{o: o}
		p.ufw.Host, p.nx.Host = m.Host(), m.Host()
		w, err := p.want(t.Context(), withAccess(nil))
		if err != nil || !slices.Equal(w.UndoWays, tc.want) || !slices.Equal(w.Ways, []guard.Way{guard.RemoteDesktop}) {
			t.Errorf("%s: ways %q, of the undo %q, %v, want %q", name, w.Ways, w.UndoWays, err, tc.want)
		}
	}
}

// UFW leaves IPv6 out on a machine with an address for IPv6. The server is then
// reachable over IPv6 from every network, so the preview stops and the check fails.
// Without such an address nothing changes. The case comes from the session of the
// read points of TSK-1042.
func TestRemoteDesktopIPv6Off(t *testing.T) {
	t.Parallel()
	const own = "allow in on tailscale0 to any port 4000 proto tcp"
	withoutIPv6 := func(address bool) func(*testing.T, *platformtest.UFW) {
		return func(t *testing.T, m *platformtest.UFW) {
			t.Helper()
			replace("/etc/default/ufw", "IPV6=yes", "IPV6=no")(t, m)
			if !address {
				return
			}
			inet6 := filepath.Join(m.Root, "/proc/net/if_inet6")
			if err := os.MkdirAll(filepath.Dir(inet6), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(inet6, []byte("20010db8000000000000000000000007 02 40 00 80 eth0\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, address := range []bool{true, false} {
		s := scene{rules: []string{own}, change: withoutIPv6(address)}
		plan, _ := s.preview(t)
		if blocked := strings.Contains(strings.Join(plan.BlockedBy, "\n"), "IPV6=yes"); blocked != address {
			t.Errorf("with an address for IPv6 %t: blocked by %q", address, plan.BlockedBy)
		}
		_, m, o := s.unit(t)
		p := &part{o: o}
		p.ufw.Host, p.nx.Host = m.Host(), m.Host()
		checks, err := p.check(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		failed := slices.ContainsFunc(checks, func(c contract.CheckResult) bool { return !c.OK && strings.Contains(c.Detail, "IPv6") })
		if failed != address {
			t.Errorf("with an address for IPv6 %t: checks %+v", address, checks)
		}
	}
}
