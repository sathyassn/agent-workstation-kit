package cli

import (
	"context"
	"encoding/json"
	"io/fs"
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
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
	"github.com/sathyassn/agent-workstation-kit/internal/units/remotedesktop"
)

const (
	desktopRule    = "allow in on tailscale0 to any port 4000 proto tcp"
	desktopRestart = "restart nxserver.service"
	desktopServer  = "/usr/NX/etc/server.cfg"
	desktopNode    = "/usr/NX/etc/node.cfg"
)

func overDesktop() []guard.Way { return []guard.Way{guard.RemoteDesktop} }

// desktopScene is one Ubuntu machine with the firewall on. Its NoMachine server is a
// stand-in of files, a package and a service: nothing here takes a connection.
type desktopScene struct {
	rules    []string
	noServer bool
	ufw      *platformtest.UFW
	o        remotedesktop.Options
}

func (s *desktopScene) journey(t *testing.T, config string) journey {
	return journey{
		config: "remote_access = true\n" + config,
		ways:   overDesktop(),
		part: func(l *partsLab) managedPart {
			var err error
			if s.ufw, err = platformtest.NewUFW(l.root, true, s.rules...); err != nil {
				t.Fatal(err)
			}
			if !s.noServer {
				if err := s.ufw.AddNoMachine(true); err != nil {
					t.Fatal(err)
				}
			}
			l.command = toolsOf(s.ufw)
			s.o = remotedesktop.Options{
				OS: platform.Linux, Host: labHost(l), Dir: "/var/lib/agent-workstation-kit/parts/remote-desktop", Guard: l.guard,
				Login: func(context.Context) (firewall.Login, error) { return firewall.Login{Way: guard.Console}, nil },
				PrivateNetwork: func(context.Context) (meshvpn.Network, error) {
					return meshvpn.Network{State: meshvpn.Up, Interface: firewallPrivate}, nil
				},
			}
			p := remoteDesktopWith(s.o)
			p.sel = desktopMachine()
			return p
		},
		before:   map[string]string{"/bin/sh": "a shell\n"},
		settings: func() string { return s.ufw.State() },
	}
}

func desktopMachine() planner.Selectors {
	return planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed}
}

// lab is a machine with the part as wskit has it, together with its own answers for a
// machine without a server.
func (s *desktopScene) lab(t *testing.T) (*partsLab, journey) {
	t.Helper()
	j := s.journey(t, "")
	lab, id := j.lab(t)
	lab.parts.Parts[id] = remoteDesktopRoot(s.o, desktopMachine())
	return lab, j
}

func applyDesktop(t *testing.T, lab *partsLab, options ...string) {
	t.Helper()
	doc := lab.preview(t, append([]string{"remote-desktop", "apply"}, options...)...)
	lab.approved(t, overDesktop(), "", "remote-desktop", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
}

func TestRemoteDesktopFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		config string
		after  map[string]string
	}{
		"as it comes": {"", map[string]string{
			desktopServer: `# Specify the TCP port where the NoMachine service is listening.
#NXTCPPort 4000
EnableUPnP none
#EnableLocalNetworkBroadcast 1
ProxyServer 192.0.2.50
EnableFirewallConfiguration 0
EnableLocalNetworkBroadcast 0
EnableLockScreen 1
`,
			desktopNode: "#EnableScreenBlanking 0\nEnableScreenBlanking 1\n",
		}},
		"without privacy": {"[remote_desktop]\nprivacy = false\n", map[string]string{
			desktopNode: "#EnableScreenBlanking 0\nEnableScreenBlanking 0\n",
		}},
	} {
		part := func(t *testing.T) journey {
			t.Helper()
			// This rule of a person keeps the port open after the undo, so the undo is
			// confirmed over the remote desktop too.
			s := desktopScene{rules: []string{"allow in on tailscale0"}}
			j := s.journey(t, tc.config)
			j.after = tc.after
			j.undoSays = []string{
				"rule of UFW for port 4000/tcp on tailscale0: now written by wskit, becomes no value",
				desktopServer + " gets back the content from before", desktopNode + " gets back the content from before",
			}
			return j
		}
		t.Run(name, func(t *testing.T) { t.Parallel(); part(t).run(t) })
		t.Run(name+", cut off", func(t *testing.T) { t.Parallel(); part(t).cutApply(t) })
		t.Run(name+", undo cut off", func(t *testing.T) { t.Parallel(); part(t).cutUndo(t) })
	}
}

// The rule comes first and the server starts again after its files are written. The undo
// closes the port, so a person confirms it at the machine itself.
func TestRemoteDesktopOpensAndClosesThePort(t *testing.T) {
	t.Parallel()
	s := desktopScene{rules: []string{"allow in on tailscale0 to any port 22 proto tcp"}}
	lab, j := s.lab(t)
	before := j.machine(t, lab)
	applyDesktop(t, lab, j.withConfig(t)...)
	got := s.ufw.Changes()
	if want := []string{"ufw prepend " + desktopRule + " comment agent-workstation-kit", desktopRestart}; !slices.Equal(got, want) {
		t.Errorf("the apply ran\n%q\nwant\n%q", got, want)
	}
	lab.want(t, contract.ExitDone, "it runs", "remote-desktop", "status")
	lab.approved(t, []guard.Way{guard.Console}, "", "remote-desktop", "revert", "--apply", "--approve-plan",
		lab.preview(t, "remote-desktop", "revert").ApprovalPhrase)
	undo := s.ufw.Changes()[len(got):]
	if !slices.Contains(undo, "ufw delete "+desktopRule) || !slices.Contains(undo, desktopRestart) {
		t.Errorf("the undo ran %q", undo)
	}
	assertMachine(t, "after the undo", j.machine(t, lab), before)
}

// Without a server the part is "not set up": no error, not done, and nothing is changed.
func TestRemoteDesktopWithoutAServer(t *testing.T) {
	t.Parallel()
	s := desktopScene{noServer: true}
	lab, j := s.lab(t)
	before := j.machine(t, lab)
	options := j.withConfig(t)
	for _, args := range [][]string{append([]string{"plan"}, options...), append([]string{"apply"}, options...), {"verify"}, {"status"}} {
		shown := lab.want(t, contract.ExitDone, "is not set up", append([]string{"remote-desktop"}, args...)...)
		if !strings.Contains(shown, remotedesktop.MakerPage) {
			t.Errorf("%s does not name the page of the maker:\n%s", args[0], shown)
		}
		for _, word := range []string{"verified", "is applied", "Approval value"} {
			if strings.Contains(shown, word) {
				t.Errorf("%s says %q:\n%s", args[0], word, shown)
			}
		}
	}
	assertMachine(t, "without a server", j.machine(t, lab), before)

	if err := s.ufw.AddNoMachine(true); err != nil { // a person installed it
		t.Fatal(err)
	}
	lab.want(t, contract.ExitDone, "nomachine-example 10.0.0-1, port 4000, it runs", "remote-desktop", "status")
	lab.want(t, contract.ExitFailed, "remote-desktop failed", "remote-desktop", "verify")
	applyDesktop(t, lab, options...)
	lab.want(t, contract.ExitDone, "verified", "remote-desktop", "verify")
}

// The part opens nothing on a machine whose firewall is off.
func TestRemoteDesktopNeedsTheFirewall(t *testing.T) {
	t.Parallel()
	s := desktopScene{}
	lab, j := s.lab(t)
	s.ufw.SetLoaded(false)
	before := j.machine(t, lab)
	lab.want(t, contract.ExitDone, "Blocked: The firewall is not active", append([]string{"remote-desktop", "apply"}, j.withConfig(t)...)...)
	assertMachine(t, "without the firewall", j.machine(t, lab), before)
}

// verify sees what the files alone do not show.
func TestRemoteDesktopVerify(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*platformtest.UFW)
		says   string
	}{
		"the firewall is not loaded": {func(m *platformtest.UFW) { m.SetLoaded(false) }, "other networks can reach the server"},
		"the server does not run": {func(m *platformtest.UFW) {
			m.SetUnit("nxserver.service", platformtest.FakeUnit{File: "enabled"})
		}, "does not run"},
		"no rule for IPv6": {func(m *platformtest.UFW) { m.DropIPv6() }, "only for IPv4"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := desktopScene{}
			lab, j := s.lab(t)
			applyDesktop(t, lab, j.withConfig(t)...)
			tc.change(s.ufw)
			lab.want(t, contract.ExitFailed, tc.says, "remote-desktop", "verify")
		})
	}
}

// Nobody confirms, so the timer puts everything back.
func TestRemoteDesktopThatNobodyConfirms(t *testing.T) {
	t.Parallel()
	s := desktopScene{}
	lab, j := s.lab(t)
	before := j.machine(t, lab)
	doc := lab.preview(t, append([]string{"remote-desktop", "apply"}, j.withConfig(t)...)...)
	lab.want(t, contract.ExitPersonMustAct, "waits for you", "remote-desktop", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	lab.timer.now += time.Hour
	lab.check(t)
	assertMachine(t, "after the time was over", j.machine(t, lab), before)
	lab.want(t, contract.ExitDone, "is not applied", "remote-desktop", "status")
}

func TestRemoteDesktopIsConnected(t *testing.T) {
	t.Parallel()
	if part := remoteDesktopPart(&guardtest.Timer{}); part.root.New == nil || !part.guarded {
		t.Error("the remote desktop is not connected under the safety timer")
	}
	s := desktopScene{}
	lab, j := s.lab(t)
	lab.parts.OpenGuarded, lab.parts.Timer = nil, nil
	doc := lab.preview(t, append([]string{"remote-desktop", "apply"}, j.withConfig(t)...)...)
	lab.want(t, contract.ExitRefused, "the safety timer does not guard it", "remote-desktop", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase)
	if got := s.ufw.Changes(); len(got) != 0 {
		t.Errorf("without a timer it ran %q", got)
	}
}

// No output and no receipt has an address from the files of the server. Only the copy
// that the undo needs has the whole file, in the folder of the administrator.
func TestRemoteDesktopNamesNoAddress(t *testing.T) {
	t.Parallel()
	const address = "192.0.2.50" // of the line ProxyServer
	s := desktopScene{}
	lab, j := s.lab(t)
	private := func(where, text string) {
		t.Helper()
		if at := strings.Index(text, address); at >= 0 {
			t.Errorf("%s has the address: ...%s", where, text[max(0, at-200):at+len(address)])
		}
	}
	options := j.withConfig(t)
	doc := lab.preview(t, append([]string{"remote-desktop", "apply"}, options...)...)
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	private("the preview", string(data))
	private("the apply", lab.want(t, contract.ExitPersonMustAct, "waits for you", "remote-desktop", "apply", "--apply", "--approve-plan", doc.ApprovalPhrase))
	lab.confirm(t)
	for _, args := range [][]string{{"plan"}, {"verify"}, {"status"}, {"status", "--json"}, {"revert"}} {
		private(strings.Join(args, " "), lab.want(t, contract.ExitDone, "", append([]string{"remote-desktop"}, args...)...))
	}
	var copies []string
	for _, folder := range []string{lab.journal, filepath.Join(lab.root, "/var/lib/agent-workstation-kit")} {
		err := filepath.WalkDir(folder, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path) //nolint:gosec // below the test's own folder
			if !strings.Contains(string(data), address) {
				return err
			}
			copies = append(copies, path)
			if info, statErr := d.Info(); statErr != nil || info.Mode().Perm()&0o077 != 0 {
				t.Errorf("others can read %s: %v", path, statErr)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range copies {
		if name := filepath.Base(path); strings.Contains(name, "receipt") || strings.HasSuffix(name, ".log") {
			t.Errorf("%s has the address", path)
		}
	}
	if len(copies) == 0 {
		t.Error("no copy for the undo was found, so this test looked in the wrong place")
	}
}
