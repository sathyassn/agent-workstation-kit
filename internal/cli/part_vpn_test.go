package cli

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/vpn"
)

const (
	vpnHost     = "db.example.org"
	vpnConfig   = "[vpn]\nprofile = \"ipsec-ikev2\"\nhosts = [\"" + vpnHost + "\"]\n"
	vpnList     = "/etc/agent-workstation-kit/vpn.json"
	vpnMacList  = "/private/etc/agent-workstation-kit/vpn.json"
	vpnSignIn   = "/etc/swanctl/conf.d/wskit-vpn.site.conf"
	vpnMain     = "/etc/swanctl/swanctl.conf"
	vpnLeft     = "its interface or its tunnel is still there"
	vpnTimer    = "wskit-vpn-refresh.timer"
	vpnTunnel   = "wskit-vpn.service"
	vpnListText = "{\n  \"destinations\": [\n    {\n      \"name\": \"" + vpnHost + "\"\n    }\n  ]\n}\n"
)

// vpnNames is a DNS that knows one host.
type vpnNames struct{}

func (vpnNames) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if host != vpnHost {
		return nil, errors.New("no such host")
	}
	return []netip.Addr{vpnAddress(8), vpnAddress(9)}, nil
}

func vpnAddress(last byte) netip.Addr { return netip.AddrFrom4([4]byte{9, 9, 9, last}) }

func (vpnNames) LookupSRV(context.Context, string, string, string) (string, []*net.SRV, error) {
	return "", nil, errors.New("no such list")
}

// vpnMachine answers for systemctl, ip, swanctl and route, and runs the job of the
// part when systemd would.
type vpnMachine struct {
	lab     *partsLab
	systemd *platformtest.Systemctl
	routes  map[string]bool
	refused bool   // the gateway does not take the sign-in
	through string // the interface of the route on a Mac
	other   string // a path that belongs to an ordinary account
	link    bool   // the interface is there without its service
	stuck   bool   // the interface does not go with its service
}

func (m *vpnMachine) hasLink() bool { return m.link || m.systemd.Unit(vpnTunnel).Active == "active" }

// ip answers for the routes and the interfaces.
func (m *vpnMachine) ip(argv []string) string {
	line, last := strings.Join(argv, " "), argv[len(argv)-1]
	var out []string
	switch {
	case strings.Contains(line, " link show"):
		out = append(out, `{"ifname":"lo"}`)
		if m.hasLink() {
			out = append(out, `{"ifname":"wskit-vpn"}`)
		}
	case strings.Contains(line, " route get "):
		dev := "eth0"
		if m.routes[last+"/32"] {
			dev = "wskit-vpn"
		}
		out = append(out, `{"dst":"`+last+`","dev":"`+dev+`"}`)
	case strings.Contains(line, "-4 route show"):
		for to := range m.routes {
			out = append(out, `{"dst":"`+strings.TrimSuffix(to, "/32")+`","dev":"wskit-vpn","protocol":"214"}`)
		}
	case strings.Contains(line, " route add "):
		m.routes[argv[4]] = true
	case strings.Contains(line, " del "):
		delete(m.routes, argv[4])
	}
	return "[" + strings.Join(out, ",") + "]"
}

func vpnNow() time.Time { return time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC) }

func (m *vpnMachine) Run(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
	line := strings.Join(spec.Argv, " ")
	say := func(text string) (contract.CommandResult, error) {
		if spec.Output != nil {
			_, err := spec.Output.Write([]byte(text))
			return contract.CommandResult{}, err
		}
		return contract.CommandResult{}, nil
	}
	switch {
	case strings.HasPrefix(line, "/usr/bin/ip "):
		return say(m.ip(spec.Argv))
	case len(spec.Argv) == 10 && strings.Contains(spec.Argv[2], vpnLeft):
		if m.link && m.systemd.Unit(vpnTunnel).Active != "active" {
			return contract.CommandResult{ExitCode: 1}, nil
		}
		return say("")
	case strings.Contains(line, "--list-conns"):
		return say("wskit-vpn: IKEv2\n  remote: " + vpnAddress(1).String() + "\n")
	case strings.Contains(line, "--initiate") && m.refused:
		return contract.CommandResult{ExitCode: 1}, nil
	case len(spec.Argv) == 7 && spec.Argv[6] == "wskit-vpn-refresh.service": // systemd runs the job
		if m.systemd.Unit(vpnTunnel).Active != "active" {
			return contract.CommandResult{}, nil
		}
		err := vpn.Job{Host: labHost(m.lab), Resolver: vpnNames{}, Now: vpnNow}.Refresh(ctx)
		if m.refused {
			err = nil // it is in the status
		}
		return contract.CommandResult{}, err
	case strings.Contains(line, "--list-sas") && !m.refused && m.systemd.Unit(vpnTunnel).Active == "active":
		// As strongSwan says it for a tunnel that carries traffic.
		return say("wskit-vpn: #1, ESTABLISHED, IKEv2\n  remote 'gateway' @ " + vpnAddress(1).String() + "[4500]\n" +
			"  wskit-vpn: #1, reqid 1, INSTALLED, TUNNEL\n")
	case strings.HasPrefix(line, "/usr/sbin/swanctl "):
		return say("")
	case strings.HasPrefix(line, "/sbin/route "):
		return say("  interface: " + m.through + "\n")
	case len(spec.Argv) == 6 && strings.Contains(spec.Argv[2], "restart \"$2\"") && !strings.Contains(spec.Argv[2], "try-reload"):
		return say("") // strongSwan has no state here
	case m.link && strings.HasSuffix(line, " start "+vpnTunnel): // the name is taken
		return contract.CommandResult{ExitCode: 1}, nil
	}
	was := m.systemd.Unit(vpnTunnel).Active == "active"
	res, err := m.systemd.Command(ctx, spec)
	if err != nil || res.ExitCode != 0 {
		return res, err
	}
	if m.systemd.Unit(vpnTunnel).Active != "active" { // systemd removes the folder, and the routes go with the interface
		if m.link = m.link || was && m.stuck; !m.link {
			clear(m.routes)
		}
		return res, os.RemoveAll(filepath.Join(m.lab.root, "/run"))
	}
	return res, nil
}

func vpnJourney(mac bool) (journey, *vpnMachine) {
	m := &vpnMachine{through: "ipsec0"}
	name, list := "ubuntu-26.04", vpnList
	before := map[string]string{
		"/bin/sh": "a shell\n", "/usr/sbin/swanctl": "a program\n", "/usr/bin/ip": "a program\n",
		vpnSignIn: "the sign-in of a person\n", "/etc/strongswan.d/charon.conf": "charon {\n}\n",
		vpnMain: "# connections {\n# }\n\n# Include config snippets\ninclude conf.d/*.conf\n",
	}
	if mac {
		name, list = "macos-26", vpnMacList
		before = map[string]string{"/sbin/route": "a program\n"}
	}
	j := journey{
		before: before, config: vpnConfig, after: map[string]string{list: vpnListText}, undoSays: []string{list + " is removed"},
		command: m.Run, settings: func() string { return m.systemd.State() },
	}
	if !mac {
		j.ways = []guard.Way{guard.Console}
	}
	j.part = func(l *partsLab) managedPart {
		m.lab, m.routes = l, map[string]bool{}
		m.systemd = platformtest.NewSystemctl(map[string]platformtest.Unit{
			vpnTunnel: {File: "disabled"}, vpnTimer: {File: "disabled"}, "strongswan.service": {File: "masked", Under: "disabled"}, // as the part packages leaves it
		})
		goos := platform.Linux
		if mac {
			goos = platform.Darwin
		}
		return newVPNPart(vpn.Options{
			Guard: l.guard, Host: labHost(l), Resolver: vpnNames{}, Now: vpnNow, OS: goos, Dir: "/var/lib/agent-workstation-kit/parts/vpn",
			Owner: func(path string) int {
				if path == m.other {
					return 1000
				}
				return 0
			},
		}, planner.Selectors{Platform: name, FormFactor: contract.FormFactorFixed})
	}
	return j, m
}

func TestVPNFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	for name, mac := range map[string]bool{"Ubuntu": false, "Mac": true} {
		for way, run := range map[string]func(journey, *testing.T){
			"whole way": journey.run, "cut off, apply": journey.cutApply, "cut off, undo": journey.cutUndo,
		} {
			t.Run(name+"/"+way, func(t *testing.T) {
				t.Parallel()
				j, _ := vpnJourney(mac)
				run(j, t)
			})
		}
	}
}

// What a person must do first stands in the preview, and nothing changes.
func TestVPNStopsAtThePreview(t *testing.T) {
	t.Parallel()
	const own = "Run: sudo chown root:root " + vpnSignIn + " && sudo chmod 600 " + vpnSignIn + ". This keeps what you wrote."
	type change = func(*testing.T, *vpnMachine)
	write := func(path, text string) change {
		return func(t *testing.T, m *vpnMachine) {
			t.Helper()
			writeLabFile(t, filepath.Join(m.lab.root, path), text)
		}
	}
	chmod := func(path string, mode os.FileMode) change {
		return func(t *testing.T, m *vpnMachine) {
			t.Helper()
			if err := os.Chmod(filepath.Join(m.lab.root, path), mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	link := func(do func(from, to string) error) change {
		return func(t *testing.T, m *vpnMachine) {
			t.Helper()
			name, other := filepath.Join(m.lab.root, vpnSignIn), filepath.Join(m.lab.root, "/srv")
			if err := errors.Join(os.Rename(name, other), do(other, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]struct {
		change func(t *testing.T, m *vpnMachine)
		says   string
	}{
		"no sign-in": {func(t *testing.T, m *vpnMachine) {
			t.Helper()
			if err := os.Remove(filepath.Join(m.lab.root, vpnSignIn)); err != nil {
				t.Fatal(err)
			}
		}, "remote_addrs = GATEWAY"},
		"a sign-in that others can read":        {chmod(vpnSignIn, 0o644), own},
		"a sign-in of an ordinary account":      {func(_ *testing.T, m *vpnMachine) { m.other = vpnSignIn }, own},
		"a folder of an ordinary account":       {func(_ *testing.T, m *vpnMachine) { m.other = "/etc/swanctl" }, "chown root:root /etc/swanctl &&"},
		"the folder itself, of another account": {func(_ *testing.T, m *vpnMachine) { m.other = "/etc/swanctl/conf.d" }, "chown root:root /etc/swanctl/conf.d &&"},
		"a folder that others can write":        {chmod("/etc/swanctl/conf.d", 0o770), "chmod go-w /etc/swanctl/conf.d"},
		"a sign-in with a second name":          {link(os.Link), "has a second name"},
		"a sign-in that is only a link":         {link(os.Symlink), "is not a plain file"},
		"a connection in the main file":         {write(vpnMain, "include conf.d/*.conf\nconnections {\n  other { }\n}\n"), "in line 2 that the kit does not know"},
		"another folder in the main file":       {write(vpnMain, "include conf.d/*.conf # the folder\ninclude /srv/*.conf\n"), "in line 2 that the kit does not know"},
		"a main file that reads no folder":      {write(vpnMain, "# include conf.d/*.conf\n"), "does not read /etc/swanctl/conf.d"},
		"an interface of somebody else":         {func(_ *testing.T, m *vpnMachine) { m.link = true }, "left over from the kit or made by another program"},
		"another connection":                    {write("/etc/swanctl/conf.d/other.conf", "x\n"), "is another VPN connection"},
		"no strongSwan":                         {func(_ *testing.T, m *vpnMachine) { m.systemd.Set("strongswan.service", platformtest.Unit{}) }, "strongSwan is not installed"},
		"only the block on its service": {func(t *testing.T, m *vpnMachine) {
			t.Helper()
			if err := os.Remove(filepath.Join(m.lab.root, "/usr/sbin/swanctl")); err != nil {
				t.Fatal(err)
			}
		}, "strongSwan is not installed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j, m := vpnJourney(false)
			lab, _ := j.lab(t)
			c.change(t, m)
			before := j.machine(t, lab)
			doc := lab.preview(t, append([]string{"vpn", "apply"}, j.withConfig(t)...)...)
			says := strings.Join(doc.BlockedBy, "\n")
			if !strings.Contains(says, c.says) {
				t.Errorf("blocked by %q, want %q", doc.BlockedBy, c.says)
			}
			// That command empties a file that is there.
			if strings.Contains(says, "sudo install") != (name == "no sign-in") {
				t.Errorf("the step does not fit: %q", says)
			}
			assertMachine(t, "after the preview", j.machine(t, lab), before)
		})
	}
}

func TestVPNOnAMacWithoutTheConnection(t *testing.T) {
	t.Parallel()
	j, m := vpnJourney(true)
	lab, _ := j.lab(t)
	const outside = "do not go through a tunnel"
	config := j.withConfig(t)
	m.through = "en0"
	doc := lab.preview(t, append([]string{"vpn", "apply"}, config...)...)
	if says := strings.Join(doc.BlockedBy, "\n"); !strings.Contains(says, "System Settings, VPN") || !strings.Contains(says, outside) {
		t.Errorf("the preview does not name the step: %q", says)
	}
	m.through = "ipsec0"
	doc = lab.preview(t, append([]string{"vpn", "apply"}, config...)...)
	lab.want(t, contract.ExitDone, "is applied and checked", "vpn", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	m.through = "en0" // the person ends the connection
	lab.want(t, contract.ExitFailed, outside, "vpn", "verify")
}

// verify asks the system for the way to each address and does not trust the numbers of
// the job.
func TestVPNVerifyLooksAtEachRoute(t *testing.T) {
	t.Parallel()
	j, m := vpnJourney(false)
	lab, _ := j.lab(t)
	doc := lab.preview(t, append([]string{"vpn", "apply"}, j.withConfig(t)...)...)
	notes := strings.Join(doc.Notes, "\n")
	for _, limit := range []string{"if it has the same address", "without the VPN after each start of the machine"} {
		if !strings.Contains(notes, limit) {
			t.Errorf("the preview does not name the limit %q: %q", limit, notes)
		}
	}
	if strings.Contains(notes, "Nothing goes out unprotected") {
		t.Errorf("the preview promises too much: %q", notes)
	}
	lab.approved(t, j.ways, "", "vpn", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	lab.want(t, contract.ExitDone, "it goes through the VPN", "vpn", "verify")
	delete(m.routes, vpnAddress(8).String()+"/32")
	shown := lab.want(t, contract.ExitFailed, "1 of its 2 addresses do not go through the VPN", "vpn", "verify")
	if strings.Contains(shown, vpnAddress(8).String()) {
		t.Errorf("verify names an address:\n%s", shown)
	}
}

// The routes stay while the tunnel is down, and the packets stop at the interface. So
// verify does not say then that a host is reached.
func TestVPNVerifyWhileTheTunnelIsDown(t *testing.T) {
	t.Parallel()
	j, m := vpnJourney(false)
	lab, _ := j.lab(t)
	doc := lab.preview(t, append([]string{"vpn", "apply"}, j.withConfig(t)...)...)
	lab.approved(t, j.ways, "", "vpn", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	m.refused = true
	looked := vpnNow().Add(-7 * time.Minute) // verify says when the job looked, not when it runs itself
	when := " when the job last looked, at " + looked.
		Local().Format("2006-01-02 15:04") // on one line, the public scan takes the call for a host name
	job := vpn.Job{Host: labHost(lab), Resolver: vpnNames{}, Now: func() time.Time { return looked }}
	if err := job.Refresh(t.Context()); !errors.Is(err, vpn.ErrTunnel) || len(m.routes) != 2 {
		t.Fatalf("the job = %v with %d routes, want a tunnel that is down and both routes", err, len(m.routes))
	}
	shown := lab.want(t, contract.ExitFailed, "it is not reached, because the VPN was not connected"+when, "vpn", "verify")
	if strings.Contains(shown, "it goes through the VPN") {
		t.Errorf("verify says that the host is reached:\n%s", shown)
	}
	m.refused = false
	if err := job.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	shown = lab.want(t, contract.ExitDone, "the VPN was connected"+when, "vpn", "verify")
	if !strings.Contains(shown, "it goes through the VPN, which was connected"+when) {
		t.Errorf("verify does not say from when the way to the host is:\n%s", shown)
	}
	// A42: the tunnel ended after the job looked. The earlier success no longer counts.
	m.refused = true
	lab.want(t, contract.ExitFailed, "the VPN is not connected now", "vpn", "verify")
}

// The interface does not go. The undo says so and does not end as finished. When a person
// removed the interface, the timer puts the VPN back, and then the undo works.
func TestVPNUndoThatLeavesTheInterface(t *testing.T) {
	t.Parallel()
	j, m := vpnJourney(false)
	lab, _ := j.lab(t)
	before := j.machine(t, lab)
	doc := lab.preview(t, append([]string{"vpn", "apply"}, j.withConfig(t)...)...)
	lab.approved(t, j.ways, "", "vpn", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	m.stuck = true
	code, shown := lab.run(t, "vpn", "revert", "--apply", "--approve-plan", lab.preview(t, "vpn", "revert").ApprovalPhrase)
	if code != contract.ExitRecoveryBlocks || !strings.Contains(shown, vpnLeft) || !strings.Contains(shown, "docs/vpn.md") {
		t.Fatalf("the undo = %d %q", code, shown)
	}
	// The service cannot start beside the interface, so the VPN is not back yet, and
	// another undo does not begin.
	lab.want(t, contract.ExitRecoveryBlocks, "still guards another change", "vpn", "revert")
	m.stuck, m.link = false, false // a person removes it
	lab.check(t)                   // and the next check of the timer puts the VPN back
	lab.want(t, contract.ExitDone, "vpn is applied", "vpn", "status")
	lab.approved(t, j.ways, "", "vpn", "revert", "--apply", "--approve-plan", lab.preview(t, "vpn", "revert").ApprovalPhrase)
	assertMachine(t, "after the second undo", j.machine(t, lab), before)
}

// The gateway does not take the sign-in, so the change goes back.
func TestVPNWithASignInThatTheGatewayRefuses(t *testing.T) {
	t.Parallel()
	j, m := vpnJourney(false)
	lab, _ := j.lab(t)
	m.refused = true
	before := j.machine(t, lab)
	doc := lab.preview(t, append([]string{"vpn", "apply"}, j.withConfig(t)...)...)
	lab.want(t, contract.ExitFailed, "the VPN gateway did not take the connection", "vpn", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	assertMachine(t, "after the refused sign-in", j.machine(t, lab), before)
}
