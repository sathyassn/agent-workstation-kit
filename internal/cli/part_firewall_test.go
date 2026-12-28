package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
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
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
)

const (
	firewallCard    = "enp1s0"
	firewallPrivate = "tailscale0"
	kitRule         = "allow in on tailscale0 to any port 22 proto tcp"
	firewallRelied  = "/var/lib/agent-workstation-kit/firewall/rules-of-yours"
)

func overSSH() []guard.Way { return []guard.Way{guard.PrivateNetworkSSH} }

func firewallLogin(address string, way guard.Way) firewall.Login {
	return firewall.Login{Way: way, Local: netip.MustParseAddrPort(address)}
}

// firewallScene is one Ubuntu machine and the person at it.
type firewallScene struct {
	on    bool
	rules []string
	// login can change between two commands.
	login firewall.Login
	// down says that the private network is not up now.
	down bool
	// ipv4Only puts the rules in the list for IPv4 only, as when they came while UFW
	// left IPv6 out.
	ipv4Only bool
	ufw      *platformtest.UFW
}

func (s *firewallScene) journey(t *testing.T, config string) journey {
	if s.login == (firewall.Login{}) {
		s.login = firewallLogin("192.0.2.7:22", guard.PrivateNetworkSSH)
	}
	return journey{
		config: "remote_access = true\n" + config,
		ways:   overSSH(),
		part: func(l *partsLab) managedPart {
			var err error
			if s.ufw, err = platformtest.NewUFW(l.root, s.on, s.rules...); err != nil {
				t.Fatal(err)
			}
			if err := s.ufw.AddCards(firewallCard); err != nil {
				t.Fatal(err)
			}
			if s.ipv4Only {
				s.ufw.SetFamilyRules(s.rules, nil)
			}
			l.command = toolsOf(s.ufw)
			p := firewallWith(firewall.Options{
				OS: platform.Linux, Host: labHost(l), Dir: "/var/lib/agent-workstation-kit/parts/firewall", Guard: l.guard,
				Login: func(context.Context) (firewall.Login, error) { return s.login, nil },
				InterfaceOf: func(a netip.Addr) (string, error) {
					return map[string]string{"192.0.2.7": firewallPrivate, "198.51.100.7": firewallCard}[a.String()], nil
				},
				PrivateNetwork: func(context.Context) (meshvpn.Network, error) {
					if s.down {
						return meshvpn.Network{State: meshvpn.Disconnected}, nil
					}
					return meshvpn.Network{State: meshvpn.Up, Interface: firewallPrivate}, nil
				},
			})
			p.sel = planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed}
			return p
		},
		before:   map[string]string{"/bin/sh": "a shell\n", "/etc/avahi/avahi-daemon.conf": "[server]\nuse-ipv4=yes\n"},
		settings: func() string { return s.ufw.State() },
	}
}

func TestFirewallOnUbuntu(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		firewallScene
		config   string
		after    map[string]string
		undoSays []string
	}{
		"off before": {
			firewallScene: firewallScene{rules: []string{"allow 8080/tcp comment 'mine'"}},
			undoSays: []string{
				"The firewall UFW: now on, becomes off", "rule of UFW for port 22/tcp on tailscale0: now written by wskit, becomes no value",
				"Avahi now: now stopped, becomes running",
			},
		},
		"on before, with mDNS": {
			// The second rule keeps SSH open after the undo.
			firewallScene: firewallScene{on: true, rules: []string{"deny 25/tcp", "allow 2222/tcp"}},
			config:        "[firewall]\nmdns = 'on-interfaces'\nmdns_interfaces = ['enp1s0']\n[ssh]\nport = 2222\n",
			after: map[string]string{
				"/etc/avahi/avahi-daemon.conf": "[server]\nuse-ipv4=yes\nallow-interfaces=enp1s0\ndeny-interfaces=tailscale0\n[publish]\npublish-workstation=no\n",
			},
			undoSays: []string{"port 5353/udp on enp1s0", "port 2222/tcp on tailscale0", "/etc/avahi/avahi-daemon.conf gets back the content from before"},
		},
		"with a rule of the person": {
			firewallScene: firewallScene{rules: []string{kitRule}},
			after: map[string]string{
				firewallRelied: "# Written by the Agent Workstation Kit. It counts on these rules of UFW, which it did not write.\nufw.rule:tailscale0:22/tcp " + kitRule + "\n",
			},
			undoSays: []string{firewallRelied + " is removed"},
		},
	} {
		part := func(t *testing.T) journey {
			t.Helper()
			s := tc.firewallScene // each run has a machine of its own
			j := s.journey(t, tc.config)
			j.after, j.undoSays = tc.after, tc.undoSays
			return j
		}
		t.Run(name, func(t *testing.T) { t.Parallel(); part(t).run(t) })
		t.Run(name+", cut off", func(t *testing.T) { t.Parallel(); part(t).cutApply(t) })
		t.Run(name+", undo cut off", func(t *testing.T) { t.Parallel(); part(t).cutUndo(t) })
	}
}

// applyFirewall needs options only the first time. The part remembers them.
func applyFirewall(t *testing.T, lab *partsLab, options ...string) {
	t.Helper()
	doc := lab.preview(t, append([]string{"firewall", "apply"}, options...)...)
	lab.approved(t, overSSH(), "", "firewall", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
}

func undoFirewall(t *testing.T, lab *partsLab, way guard.Way) {
	t.Helper()
	lab.approved(t, []guard.Way{way}, "", "firewall", "revert", "--apply", "--approve-plan", lab.preview(t, "firewall", "revert").ApprovalPhrase)
}

// A12: the kit adds its rule beside a rule of a person that only IPv4 has. The undo
// keeps it, because UFW would delete the rule of the person with it, and says so.
// Without such a rule the undo takes the rule of the kit away as before.
func TestFirewallUndoBesideYourRule(t *testing.T) {
	t.Parallel()
	const stays = "A rule of yours for port 22 was there before, so this rule stays. Remove it yourself if you do not need it."
	for name, ipv4Only := range map[string]bool{"a rule of yours for IPv4 only": true, "no rule of yours": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := firewallScene{on: true, ipv4Only: ipv4Only}
			undoWay := guard.Console // the undo closes SSH again
			if ipv4Only {
				s.rules, undoWay = []string{kitRule}, guard.PrivateNetworkSSH
			}
			j := s.journey(t, "")
			lab, _ := j.lab(t)
			applyFirewall(t, lab, j.withConfig(t)...)
			// Verify keeps the way of the plan and does not decide anew.
			lab.want(t, contract.ExitDone, "verified", "firewall", "verify")
			lab.want(t, contract.ExitDone, "Nothing to change.", append([]string{"firewall", "apply"}, j.withConfig(t)...)...)
			said := strings.Join(lab.preview(t, "firewall", "revert").Notes, "\n")
			if strings.Contains(said, stays) != ipv4Only {
				t.Errorf("the preview of the undo says %q: %t, want %t", stays, !ipv4Only, ipv4Only)
			}
			undoFirewall(t, lab, undoWay)
			data, err := os.ReadFile(filepath.Join(lab.root, "/etc/ufw/user.rules")) //nolint:gosec // below the test's own folder
			if err != nil {
				t.Fatal(err)
			}
			v4, v6, _ := strings.Cut(string(data), "\nv6\n")
			kept := strings.Contains(v6, kitRule+" comment")
			if ipv4Only && (!strings.Contains(v4, kitRule) || !kept) {
				t.Errorf("after the undo, your rule or the one beside it is gone:\n%s", data)
			}
			if !ipv4Only && strings.Contains(string(data), "port 22") {
				t.Errorf("after the undo, a rule of the kit is left:\n%s", data)
			}
			lab.want(t, contract.ExitDone, "is not applied", "firewall", "status")
		})
	}
}

// A12: nobody confirms, so the timer takes the change back. The rule beside a rule of
// the person stays, and that is settled: the take-back closes the run.
func TestFirewallTakeBackBesideYourRule(t *testing.T) {
	t.Parallel()
	s := firewallScene{on: true, ipv4Only: true, rules: []string{kitRule}}
	j := s.journey(t, "")
	lab, _ := j.lab(t)
	doc := lab.preview(t, append([]string{"firewall", "apply"}, j.withConfig(t)...)...)
	lab.want(t, contract.ExitPersonMustAct, "waits for you", "firewall", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	lab.timer.now += time.Hour
	lab.check(t)
	lab.want(t, contract.ExitDone, "is not applied", "firewall", "status")
	data, err := os.ReadFile(filepath.Join(lab.root, "/etc/ufw/user.rules")) //nolint:gosec // below the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	if v4, _, _ := strings.Cut(string(data), "\nv6\n"); !strings.Contains(v4, kitRule) {
		t.Errorf("the take-back took your rule away:\n%s", data)
	}
}

// UFW was on before the kit and let no SSH in. The undo closes it again, so a person
// confirms it at the machine, and not over SSH.
func TestFirewallUndoThatClosesSSH(t *testing.T) {
	t.Parallel()
	s := firewallScene{on: true, rules: []string{"deny 25/tcp"}, login: firewall.Login{Way: guard.Console}}
	j := s.journey(t, "")
	lab, _ := j.lab(t)
	before := j.machine(t, lab)
	applyFirewall(t, lab, j.withConfig(t)...)
	undoFirewall(t, lab, guard.Console)
	assertMachine(t, "after the undo", j.machine(t, lab), before)
}

// The VPN needs UDP ports 500 and 4500 of other machines. The firewall stops nothing
// that leaves this one, so they stay free, and the answers to them come in.
func TestFirewallLeavesTheWayOutFree(t *testing.T) {
	t.Parallel()
	for name, on := range map[string]bool{"off before": false, "on before": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := firewallScene{on: on, rules: []string{"allow 22/tcp"}}
			j := s.journey(t, "[firewall]\nmdns = 'on'\n")
			lab, _ := j.lab(t)
			applyFirewall(t, lab, j.withConfig(t)...)
			now, err := linux.UFW{Host: s.ufw.Host()}.Look(t.Context())
			if err != nil || !now.On || now.Outgoing != linux.UFWAllow {
				t.Errorf("on = %t, what leaves = %q, %v", now.On, now.Outgoing, err)
			}
			if slices.ContainsFunc(now.Rules, func(r linux.UFWRule) bool { return r.Out }) {
				t.Errorf("a rule is about what leaves the machine: %q", s.ufw.Changes())
			}
			for _, line := range s.ufw.Changes() {
				if strings.Contains(line, "outgoing") || strings.Contains(line, " out ") {
					t.Errorf("the part ran %q", line)
				}
			}
		})
	}
}

// Nobody confirms, so the timer puts everything back.
func TestFirewallThatNobodyConfirms(t *testing.T) {
	t.Parallel()
	s := firewallScene{rules: []string{"allow 8080/tcp"}}
	j := s.journey(t, "[firewall]\nmdns = 'on'\n")
	lab, _ := j.lab(t)
	before := j.machine(t, lab)
	doc := lab.preview(t, append([]string{"firewall", "apply"}, j.withConfig(t)...)...)
	lab.want(t, contract.ExitPersonMustAct, "waits for you", "firewall", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	lab.timer.now += time.Hour
	lab.check(t)
	assertMachine(t, "after the time was over", j.machine(t, lab), before)
	lab.want(t, contract.ExitDone, "is not applied", "firewall", "status")
}

// The rule for the connection comes before everything that closes, and turning on comes
// last. The undo goes the other way.
func TestFirewallNeverClosesBeforeItOpens(t *testing.T) {
	t.Parallel()
	s := firewallScene{}
	j := s.journey(t, "")
	lab, _ := j.lab(t)
	applyFirewall(t, lab, j.withConfig(t)...)
	onlyUFW := func(lines []string) []string {
		return slices.DeleteFunc(lines, func(line string) bool { return !strings.HasPrefix(line, "ufw ") })
	}
	want := []string{"ufw prepend " + kitRule + " comment agent-workstation-kit", "ufw enable"}
	if got := onlyUFW(s.ufw.Changes()); !slices.Equal(got, want) {
		t.Errorf("the apply ran\n%q\nwant\n%q", got, want)
	}
	done := len(s.ufw.Changes())
	undoFirewall(t, lab, guard.PrivateNetworkSSH)
	want = []string{"ufw disable", "ufw delete " + kitRule}
	if got := onlyUFW(s.ufw.Changes()[done:]); !slices.Equal(got, want) {
		t.Errorf("the undo ran\n%q\nwant\n%q", got, want)
	}
}

// Somebody on the local network gets a rule for now. The same command over the private
// network takes it away, and from the same place it changes nothing.
func TestFirewallRuleForTheLocalNetwork(t *testing.T) {
	t.Parallel()
	s := firewallScene{login: firewallLogin("198.51.100.7:22", "")}
	j := s.journey(t, "")
	lab, _ := j.lab(t)
	const local = "ufw prepend allow in on enp1s0 to any port 22 proto tcp comment agent-workstation-kit"
	applyFirewall(t, lab, j.withConfig(t)...)
	if got := s.ufw.Changes(); got[0] != local {
		t.Errorf("the first change is %q, want %q", got[0], local)
	}
	lab.want(t, contract.ExitDone, "Nothing to change.", "firewall", "apply")

	s.login = firewallLogin("192.0.2.7:22", guard.PrivateNetworkSSH)
	done := len(s.ufw.Changes())
	applyFirewall(t, lab)
	if got := s.ufw.Changes()[done:]; !slices.Equal(got, []string{"ufw delete allow in on enp1s0 to any port 22 proto tcp"}) {
		t.Errorf("over the private network it ran %q", got)
	}
	lab.want(t, contract.ExitDone, "Nothing to change.", "firewall", "apply")
	lab.want(t, contract.ExitDone, "verified", "firewall", "verify")
}

// verify sees what the settings alone do not show.
func TestFirewallVerify(t *testing.T) {
	t.Parallel()
	run := func(line string) func(s *firewallScene) error {
		return func(s *firewallScene) error {
			_, err := s.ufw.Run(t.Context(), platform.ExecSpec{Argv: append([]string{"/usr/sbin/ufw"}, strings.Fields(line)...)})
			return err
		}
	}
	// Somebody sets UFW to leave IPv6 alone, on a machine with these addresses.
	withoutIPv6 := func(addresses string) func(s *firewallScene) error {
		return func(s *firewallScene) error {
			writeLabFile(t, filepath.Join(s.ufw.Root, "/proc/net/if_inet6"), addresses)
			name := filepath.Join(s.ufw.Root, "/etc/default/ufw")
			data, err := os.ReadFile(name) //nolint:gosec // below the test's own folder
			if err != nil {
				return err
			}
			s.ufw.DropIPv6()
			return os.WriteFile(name, []byte(strings.Replace(string(data), "IPV6=yes", "IPV6=no", 1)), 0o600) //nolint:gosec // below the test's own folder
		}
	}
	const (
		loopback = "00000000000000000000000000000001 01 80 10 80       lo\n"
		private  = "20010db8000000000000000000000007 05 80 00 80 tailscale0\n"
		wayIn    = "SSH over the private network, port 22/tcp on tailscale0"
	)
	for name, tc := range map[string]struct {
		change func(s *firewallScene) error
		says   string
		rules  []string // of the person, before
		passes bool
	}{
		"UFW is not loaded":     {change: func(s *firewallScene) error { s.ufw.SetLoaded(false); return nil }, says: "UFW is not active"},
		"no rule for IPv6":      {change: func(s *firewallScene) error { s.ufw.DropIPv6(); return nil }, says: "only for IPv4"},
		"a new local network":   {change: func(s *firewallScene) error { return s.ufw.AddCards("enp9s0") }, says: "mDNS on enp9s0"},
		"nothing else happened": {change: func(*firewallScene) error { return nil }, says: "PASS " + wayIn, passes: true},
		"your rule is there":    {change: func(*firewallScene) error { return nil }, says: "PASS " + wayIn, rules: []string{kitRule}, passes: true},
		"your rule is gone": {
			change: run("delete " + kitRule), rules: []string{kitRule},
			says: "FAIL " + wayIn + ": the kit counts on your rule `" + kitRule + "`, and it is gone or no longer works: no rule lets it in",
		},
		"your rule for mDNS is gone": {
			change: run("delete allow in on enp1s0 to any port 5353 proto udp"), rules: []string{"allow in on enp1s0 to any port 5353 proto udp"},
			says: "FAIL port 5353/udp on enp1s0: the kit counts on your rule",
		},
		"the private network is down":  {change: func(s *firewallScene) error { s.down = true; return nil }, says: "nobody gets in this way now: the private network is turned off"},
		"IPv6 is left out":             {change: withoutIPv6(loopback + private), says: "FAIL IPv6: UFW leaves IPv6 out"},
		"IPv6 is left out, no address": {change: withoutIPv6(loopback), says: "PASS IPv6: not proven: UFW leaves IPv6 out", passes: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := firewallScene{rules: tc.rules}
			j := s.journey(t, "[firewall]\nmdns = 'on'\n")
			lab, _ := j.lab(t)
			applyFirewall(t, lab, j.withConfig(t)...)
			if err := tc.change(&s); err != nil {
				t.Fatal(err)
			}
			if tc.passes {
				lab.want(t, contract.ExitDone, tc.says, "firewall", "verify")
				return
			}
			lab.want(t, contract.ExitFailed, tc.says, "firewall", "verify")
		})
	}
}

// aloneHere is a machine on which this program is the only one, below a connection of
// SSH or below nothing.
type aloneHere struct{ here, there string }

func (r aloneHere) Running(context.Context) ([]platform.RunningProcess, error) {
	const sshd = 77
	process := func(pid int, name string) platform.RunningProcess {
		return platform.RunningProcess{ProcessIdentity: platform.ProcessIdentity{PID: pid, StartTime: "1", BootID: "boot"}, Name: name}
	}
	self := process(os.Getpid(), "wskit")
	if r.here == "" {
		return []platform.RunningProcess{self}, nil
	}
	self.Parent = sshd
	return []platform.RunningProcess{self, process(sshd, "sshd-session")}, nil
}

func (r aloneHere) Connected(context.Context) ([]platform.NetworkConnection, error) {
	if r.here == "" || r.here == "hidden" {
		return nil, nil
	}
	c, err := platform.ParseConnection(r.here, r.there)
	c.PIDs = []int{77}
	return []platform.NetworkConnection{c}, err
}

// personAtScreen is a person at the screen of this machine, with a window that runs
// wskit, while another program runs.
type personAtScreen struct{ other string }

func (r personAtScreen) Running(context.Context) ([]platform.RunningProcess, error) {
	process := func(pid, parent, uid int, name string) platform.RunningProcess {
		return platform.RunningProcess{ProcessIdentity: platform.ProcessIdentity{PID: pid, StartTime: "1", BootID: "boot"}, Parent: parent, UID: uid, Name: name}
	}
	self := os.Getpid()
	out := []platform.RunningProcess{
		process(10, 1, 501, "loginwindow"),
		process(11, 1, 0, "gdm-session-wor"),
		process(12, 11, 501, "gdm-wayland-ses"),
		process(13, 1, 501, "terminal"),
		process(self, 13, 0, "wskit"),
	}
	if r.other != "" {
		out = append(out, process(20, 1, 501, r.other))
	}
	return out, nil
}

func (personAtScreen) Connected(context.Context) ([]platform.NetworkConnection, error) {
	return nil, nil
}

// A program for remote control that runs without a connection that the system shows
// leaves the person at the screen at the machine, and the login names it (A04).
func TestFirewallScreenLoginWithRemoteScreen(t *testing.T) {
	t.Parallel()
	if got, err := ownLogin(t.Context(), personAtScreen{}); err != nil || got.Way != guard.Console || got.RemoteControl != "" {
		t.Fatalf("alone at the screen: %+v, %v", got, err)
	}
	for _, other := range []string{"screensharingd", "ARDAgent", "TeamViewer", "gnome-remote-de"} {
		got, err := ownLogin(t.Context(), personAtScreen{other})
		if err != nil || got.Way != guard.Console || got.RemoteControl != other || got.Local.IsValid() {
			t.Errorf("with %s: %+v, %v", other, got, err)
		}
	}
}

// The firewall gets the login as the safety timer finds it.
func TestFirewallKnowsTheLogin(t *testing.T) {
	t.Parallel()
	const here, there = "198.51.100.7:2222", "198.51.100.9:50000"
	got, err := ownLogin(t.Context(), aloneHere{here, there})
	if err != nil || got.Way == guard.PrivateNetworkSSH || got.Way == guard.Console || got.Local.String() != here {
		t.Errorf("a local network: way %q, port %d, %v", got.Way, got.Local.Port(), err)
	}
	if got, err := ownLogin(t.Context(), aloneHere{here: "hidden"}); err != nil || got.Way == guard.Console || got.Local.IsValid() {
		t.Errorf("a connection that the system does not show: way %q, %v", got.Way, err)
	}
	if _, err := ownLogin(t.Context(), aloneHere{}); !errors.Is(err, firewall.ErrNoLogin) {
		t.Errorf("no connection: %v", err)
	}
	if part := firewallPart(&guardtest.Timer{}); part.root.New == nil || !part.guarded {
		t.Error("the firewall is not connected under the safety timer")
	}
}

// Without the safety timer nothing is changed.
func TestFirewallNeedsTheTimer(t *testing.T) {
	t.Parallel()
	s := firewallScene{}
	j := s.journey(t, "")
	lab, _ := j.lab(t)
	lab.parts.OpenGuarded, lab.parts.Timer = nil, nil
	doc := lab.preview(t, append([]string{"firewall", "apply"}, j.withConfig(t)...)...)
	lab.want(t, contract.ExitRefused, "the safety timer does not guard it", "firewall", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	if got := s.ufw.Changes(); len(got) != 0 {
		t.Errorf("without a timer it ran %q", got)
	}
}

func TestFirewallOfAMac(t *testing.T) {
	t.Parallel()
	part := func() journey {
		var mac *platformtest.AppFirewall
		return journey{
			part: func(l *partsLab) managedPart {
				mac = platformtest.NewAppFirewall(true)
				l.command = toolsOf(mac)
				p := firewallWith(firewall.Options{
					OS: platform.Darwin, Host: labHost(l), Dir: "/var/lib/agent-workstation-kit/parts/firewall", Guard: l.guard,
					Login:       func(context.Context) (firewall.Login, error) { return firewall.Login{Way: guard.Console}, nil },
					InterfaceOf: func(netip.Addr) (string, error) { return "", nil },
				})
				p.sel = planner.Selectors{Platform: "macos-26", FormFactor: contract.FormFactorFixed}
				return p
			},
			ways:     []guard.Way{guard.Console}, // the plan of this Mac takes no incoming access
			undoSays: []string{"The firewall of macOS: now on, becomes off", "Stealth mode: no answer to somebody who looks for open ports: now on, becomes off"},
		}
	}
	t.Run("whole way", func(t *testing.T) { t.Parallel(); part().run(t) })
	t.Run("cut off", func(t *testing.T) { t.Parallel(); part().cutApply(t) })
	t.Run("undo cut off", func(t *testing.T) { t.Parallel(); part().cutUndo(t) })
}

// No output, no receipt and no file of the kit has an address or a comment of a person.
func TestFirewallNamesNoAddress(t *testing.T) {
	t.Parallel()
	const name = "made-up-name"
	s := firewallScene{rules: []string{"allow from 203.0.113.9 to any port 22 proto tcp comment '" + name + "'"}, login: firewallLogin("198.51.100.7:22", "")}
	j := s.journey(t, "")
	lab, _ := j.lab(t)
	private := func(where, text string) {
		t.Helper()
		for _, word := range []string{"203.0.113.9", "198.51.100.7", "192.0.2.7", name} {
			if at := strings.Index(text, word); at >= 0 {
				t.Errorf("%s has %q: ...%s", where, word, text[max(0, at-200):at+len(word)])
			}
		}
	}
	say := func(args ...string) {
		private(strings.Join(args, " "), lab.want(t, contract.ExitDone, "", append([]string{"firewall"}, args...)...))
	}
	options := j.withConfig(t)
	say(append([]string{"plan"}, options...)...)
	doc := lab.preview(t, append([]string{"firewall", "apply"}, options...)...)
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	private("the preview", string(data))
	private("the apply", lab.want(t, contract.ExitPersonMustAct, "waits for you", "firewall", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase))
	lab.confirm(t)
	for _, args := range [][]string{{"verify"}, {"status"}, {"status", "--json"}, {"revert"}} {
		say(args...)
	}
	read := 0
	for _, folder := range []string{lab.journal, filepath.Join(lab.root, "/var/lib/agent-workstation-kit")} {
		err := filepath.WalkDir(folder, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path) //nolint:gosec // below the test's own folder
			private(path, string(data))
			read++
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if read == 0 {
		t.Fatal("no file of the kit was read")
	}
}
