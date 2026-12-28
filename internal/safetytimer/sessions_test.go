package safetytimer

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// host is a made-up list of processes and connections.
type host struct {
	running   []platform.RunningProcess
	connected []platform.NetworkConnection
	err       error
}

func (h *host) Running(context.Context) ([]platform.RunningProcess, error) { return h.running, nil }

func (h *host) Connected(context.Context) ([]platform.NetworkConnection, error) {
	return h.connected, h.err
}

// add starts a process. Its number is also its start time.
func (h *host) add(pid, parent, uid int, name string) {
	h.running = append(h.running, platform.RunningProcess{
		ProcessIdentity: platform.ProcessIdentity{BootID: "b", PID: pid, StartTime: strconv.Itoa(pid)},
		Parent:          parent, UID: uid, Name: name, Started: int64(pid),
	})
}

// addServer starts a process of the installed NoMachine server.
func (h *host) addServer(pid, parent int, name string) {
	h.add(pid, parent, 110, name)
	h.running[len(h.running)-1].NoMachineServer = true
}

func (h *host) link(local, remote netip.Addr, pids ...int) {
	h.connected = append(h.connected, platform.NetworkConnection{
		Local: netip.AddrPortFrom(local, 22), Remote: netip.AddrPortFrom(remote, 50000), PIDs: pids,
	})
}

// Addresses: here and there are in the private network, and the rest is not.
func here() netip.Addr  { return netip.AddrFrom4([4]byte{100, 100, 1, 1}) }
func there() netip.Addr { return netip.AddrFrom4([4]byte{100, 100, 1, 2}) }
func hereV6() netip.Addr {
	return netip.AddrFrom16([16]byte{0xfd, 0x7a, 0x11, 0x5c, 0xa1, 0xe0, 15: 1})
}
func thereV6() netip.Addr {
	return netip.AddrFrom16([16]byte{0xfd, 0x7a, 0x11, 0x5c, 0xa1, 0xe0, 15: 2})
}
func elsewhere() netip.Addr { return netip.AddrFrom4([4]byte{192, 0, 2, 7}) }
func loopback() netip.Addr  { return netip.AddrFrom4([4]byte{127, 0, 0, 1}) }

// ssh adds a login through sshd as Ubuntu and macOS make it: the process with
// administrator rights, the one of the person, a shell, sudo and this program.
func (h *host) ssh(first int, local, remote netip.Addr) (self int) {
	h.add(first, 10, 0, "sshd-session")
	h.add(first+1, first, 1000, "sshd-session")
	h.add(first+2, first+1, 1000, "bash")
	h.add(first+3, first+2, 0, "sudo")
	h.add(first+4, first+3, 0, "wskit")
	h.link(local, remote, first, first+1)
	return first + 4
}

func newHost() *host {
	h := &host{}
	h.add(1, 0, 0, "systemd")
	h.add(10, 1, 0, "sshd")
	return h
}

func TestOwnConnection(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		build func(h *host) (self int)
		pid   int // of the connection, or 0 for none
		way   Way
	}{
		"private network":            {func(h *host) int { return h.ssh(100, here(), there()) }, 100, WayPrivateSSH},
		"private network, IPv6":      {func(h *host) int { return h.ssh(100, hereV6(), thereV6()) }, 100, WayPrivateSSH},
		"another network":            {func(h *host) int { return h.ssh(100, elsewhere(), elsewhere()) }, 100, WayOther},
		"to the own private address": {func(h *host) int { return h.ssh(100, here(), here()) }, 100, WayOther},
		"through a tunnel on the machine": {
			func(h *host) int { return h.ssh(100, loopback(), loopback()) }, 100, WayOther,
		},
		"an old sshd with one name": {func(h *host) int {
			h.add(100, 10, 0, "sshd")
			h.add(101, 100, 1000, "sshd")
			h.add(102, 101, 0, "wskit")
			h.link(here(), there(), 100, 101)
			return 102
		}, 100, WayPrivateSSH},
		"an administrator who logs in directly": {func(h *host) int {
			h.add(100, 10, 0, "sshd-session")
			h.add(101, 100, 0, "sshd-session")
			h.add(102, 101, 0, "wskit")
			h.link(here(), there(), 100, 101)
			return 102
		}, 100, WayPrivateSSH},
		"a connection that the system does not show": {func(h *host) int {
			self := h.ssh(100, here(), there())
			h.connected = nil
			return self
		}, 100, WayOther},
		"a program that calls itself sshd": {func(h *host) int {
			h.add(100, 1, 1000, "sshd")
			h.add(101, 100, 0, "wskit")
			h.link(here(), there(), 100)
			return 101
		}, 0, ""},
		"the SSH server of the network client": {func(h *host) int {
			h.add(100, 1, 0, "tailscaled")
			h.add(101, 100, 1000, "bash")
			h.add(102, 101, 0, "wskit")
			h.link(here(), there(), 100)
			return 102
		}, 0, ""},
		"a terminal that outlived its connection": {func(h *host) int {
			h.add(100, 1, 1000, "tmux: server")
			h.add(101, 100, 1000, "bash")
			h.add(102, 101, 0, "wskit")
			h.ssh(200, here(), there())
			return 102
		}, 0, ""},
		"a job of the system": {func(h *host) int { h.add(100, 1, 0, "wskit"); return 100 }, 0, ""},
		"not in the list":     {func(*host) int { return 999 }, 0, ""},
		"parents in a ring":   {func(h *host) int { h.add(100, 101, 0, "a"); h.add(101, 100, 0, "b"); return 100 }, 0, ""},
		"a text console": {func(h *host) int {
			h.add(100, 1, 0, "login")
			h.add(101, 100, 1000, "bash")
			h.add(102, 101, 0, "wskit")
			return 102
		}, 100, WayConsole},
		"a text console of Ubuntu, and a program with a name of macOS": {func(h *host) int {
			h.add(90, 1, 1001, "loginwindow")
			h.add(100, 1, 0, "login")
			h.add(101, 100, 1000, "bash")
			h.add(102, 101, 0, "wskit")
			return 102
		}, 100, WayConsole},
		"the desktop at the machine": {func(h *host) int { return h.desktop() }, 101, WayConsole},
		"the desktop from far away": {func(h *host) int {
			self := h.desktop()
			h.addServer(200, 1, "nxserver.bin")
			h.addServer(201, 200, "nxnode.bin")
			h.link(here(), there(), 200, 201)
			h.addServer(300, 1, "nxserver.bin")
			h.link(here(), elsewhere(), 300)
			h.addServer(400, 1, "nxserver.bin")
			h.link(loopback(), loopback(), 400)
			return self
		}, 300, WayRemoteDesktop},
		"the desktop at the machine, and a program that calls itself NoMachine": {func(h *host) int {
			self := h.desktop()
			for i, name := range []string{"nxd", "nxserver.bin", "nxnode.bin"} {
				h.add(200+i, 1, 1001, name)
				h.link(here(), elsewhere(), 200+i)
			}
			return self
		}, 101, WayConsole},
		"the desktop at the machine, and somebody here connects to the server": {func(h *host) int {
			self := h.desktop()
			h.addServer(200, 1, "nxserver.bin")
			h.add(300, 1, 1001, "nc")
			h.link(here(), here(), 200)
			h.link(here(), elsewhere(), 200) // from another address of this machine
			h.connected = append(h.connected, platform.NetworkConnection{
				Local: netip.AddrPortFrom(elsewhere(), 50000), Remote: netip.AddrPortFrom(here(), 22), PIDs: []int{300},
			})
			return self
		}, 101, WayConsole},
		"a window on a Mac": {func(h *host) int {
			h.add(100, 1, 501, "loginwindow")
			h.add(200, 1, 501, "Terminal")
			h.add(201, 200, 0, "login")
			h.add(202, 201, 501, "zsh")
			h.add(203, 202, 0, "wskit")
			return 203
		}, 100, WayConsole},
		"Screen Sharing to a Mac": {func(h *host) int {
			self := h.macWindow()
			h.addScreenSharing(300, 0)
			h.linkPort(here(), elsewhere(), platform.ScreenSharingPort, 300)
			return self
		}, 300, WayRemoteDesktop},
		"Screen Sharing to a Mac that does not show the connection": {func(h *host) int {
			self := h.macWindow()
			h.addScreenSharing(300, 0)
			return self
		}, 100, WayConsole},
		"Screen Sharing from a Mac to another": {func(h *host) int {
			self := h.macWindow()
			h.addScreenSharing(300, 0)
			h.linkPort(here(), elsewhere(), 50000, 300)
			return self
		}, 100, WayConsole},
		// A name proves no server. The program is named, and the person decides.
		"a window on a Mac, and a program that calls itself screensharingd": {func(h *host) int {
			self := h.macWindow()
			h.add(300, 1, 501, platform.ScreenSharingName)
			h.linkPort(here(), elsewhere(), platform.ScreenSharingPort, 300)
			return self
		}, 100, WayConsole},
		"Remote Management of a Mac without a connection shown": {func(h *host) int {
			self := h.macWindow()
			h.add(300, 1, 501, "ARDAgent")
			return self
		}, 100, WayConsole},
		"another remote desktop program on a Mac": {func(h *host) int {
			self := h.macWindow()
			h.add(300, 1, 0, "TeamViewer_Deskt")
			return self
		}, 100, WayConsole},
		"GNOME Remote Desktop at a window": {func(h *host) int {
			self := h.desktop()
			h.add(300, 110, 1000, "gnome-remote-de")
			return self
		}, 101, WayConsole},
		"a Mac where only somebody else is at the screen": {func(h *host) int {
			h.add(100, 1, 502, "loginwindow")
			h.add(201, 1, 501, "tmux")
			h.add(203, 201, 0, "wskit")
			return 203
		}, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost()
			s := systemSessions{r: h, pid: tc.build(h), mac: strings.Contains(name, " Mac")}
			own, err := s.Own(t.Context())
			if tc.pid == 0 {
				if !errors.Is(err, ErrNoConnection) {
					t.Fatalf("Own = %+v, %v, want ErrNoConnection", own, err)
				}
				return
			}
			if err != nil || own.Connection.PID != tc.pid || own.Way != tc.way || !own.Connection.Valid() {
				t.Fatalf("Own = %+v, %v, want process %d and %q", own, err, tc.pid, tc.way)
			}
			// At the screen, a program for remote control (here always process 300) is
			// named, because wskit cannot tell whether the person came through it (A04).
			remote := own.Way == WayConsole && slices.ContainsFunc(h.running, func(p platform.RunningProcess) bool { return p.PID == 300 && p.Name != "nc" })
			if (own.RemoteControl != "") != remote {
				t.Errorf("RemoteControl = %q, want one: %t", own.RemoteControl, remote)
			}
			// What a person confirms with must be on the list, or an old connection
			// would count as a new one.
			open, err := s.Open(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			listed := false
			for _, o := range open {
				listed = listed || o.Connection == own.Connection
				if o.Way == WayRemoteDesktop && !slices.ContainsFunc(h.running, func(p platform.RunningProcess) bool {
					return p.ProcessIdentity == o.Connection && (p.NoMachineServer || p.ScreenSharingServer)
				}) {
					t.Errorf("Open calls process %d a remote desktop", o.Connection.PID)
				}
			}
			if !listed {
				t.Errorf("Open = %+v does not have %+v", open, own)
			}
		})
	}
}

// addScreenSharing starts the Screen Sharing server of macOS, as launchd does.
func (h *host) addScreenSharing(pid, uid int) {
	h.add(pid, 1, uid, platform.ScreenSharingName)
	h.running[len(h.running)-1].ScreenSharingServer = uid == 0
}

// macWindow adds a person at the screen of a Mac with a window.
func (h *host) macWindow() (self int) {
	h.add(100, 1, 501, "loginwindow")
	h.add(200, 1, 501, "Terminal")
	h.add(201, 200, 0, "login")
	h.add(202, 201, 501, "zsh")
	h.add(203, 202, 0, "wskit")
	return 203
}

// desktop adds a person at the screen with a window.
func (h *host) desktop() (self int) {
	h.add(100, 1, 0, "gdm3")
	h.add(101, 100, 0, "gdm-session-wor")
	h.add(102, 101, 1000, "gdm-wayland-ses")
	h.add(110, 1, 1000, "systemd")
	h.add(111, 110, 1000, "gnome-terminal-")
	h.add(112, 111, 1000, "bash")
	h.add(113, 112, 0, "wskit")
	return 113
}

// linkPort is a connection to another port than the one of the login.
func (h *host) linkPort(local, remote netip.Addr, port uint16, pids ...int) {
	h.link(local, remote, pids...)
	h.connected[len(h.connected)-1].Local = netip.AddrPortFrom(local, port)
}

// The firewall keeps this end open. A wrong one would shut the person out, so in
// doubt there is none.
func TestTheEndOfTheOwnLogin(t *testing.T) {
	t.Parallel()
	// admin is a login of the administrator, whose process also holds tunnels.
	admin := func(h *host, outer bool) int {
		h.add(100, 10, 0, "sshd-session")
		h.add(101, 100, 0, "sshd-session")
		h.add(102, 101, 0, "wskit")
		h.linkPort(loopback(), loopback(), 5000, 101) // a tunnel
		if outer {
			h.link(here(), there(), 100, 101)
		} else {
			h.link(here(), there(), 101)
		}
		h.linkPort(here(), there(), 5001, 101) // another one
		return 102
	}
	const ssh = 22
	for name, tc := range map[string]struct {
		build func(h *host) (self int)
		way   Way
		end   netip.AddrPort
	}{
		"private network": {func(h *host) int { return h.ssh(100, here(), there()) }, WayPrivateSSH, netip.AddrPortFrom(here(), ssh)},
		"a local network": {func(h *host) int { return h.ssh(100, elsewhere(), elsewhere()) }, WayOther, netip.AddrPortFrom(elsewhere(), ssh)},
		"another port": {func(h *host) int {
			h.add(100, 10, 0, "sshd-session")
			h.add(101, 100, 0, "wskit")
			h.linkPort(hereV6(), thereV6(), 2222, 100)
			return 101
		}, WayPrivateSSH, netip.AddrPortFrom(hereV6(), 2222)},
		"with tunnels":                       {func(h *host) int { return admin(h, true) }, WayPrivateSSH, netip.AddrPortFrom(here(), ssh)},
		"with tunnels that look like logins": {func(h *host) int { return admin(h, false) }, WayOther, netip.AddrPort{}},
		"not shown by the system": {func(h *host) int {
			self := h.ssh(100, here(), there())
			h.connected = nil
			return self
		}, WayOther, netip.AddrPort{}},
		"at the machine": {func(h *host) int { return h.desktop() }, WayConsole, netip.AddrPort{}},
		"remote desktop": {func(h *host) int {
			self := h.desktop()
			h.addServer(200, 1, "nxserver.bin")
			h.linkPort(here(), there(), 4000, 200)
			return self
		}, WayRemoteDesktop, netip.AddrPortFrom(here(), 4000)},
		"remote desktop with two connections": {func(h *host) int {
			self := h.desktop()
			h.addServer(200, 1, "nxserver.bin")
			h.linkPort(here(), there(), 4000, 200)
			h.linkPort(elsewhere(), there(), 4000, 200)
			return self
		}, WayRemoteDesktop, netip.AddrPort{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost()
			got, err := systemSessions{r: h, pid: tc.build(h)}.login(t.Context())
			want := Login{Way: tc.way, Local: tc.end}
			if err != nil || got != want {
				t.Errorf("login = %+v, %v, want %+v", got, err, want)
			}
		})
	}
	// This test is not in the made-up list.
	if got, err := OwnLogin(t.Context(), newHost()); !errors.Is(err, ErrNoConnection) || got != (Login{}) {
		t.Errorf("OwnLogin without a connection = %v, want ErrNoConnection", err)
	}
	broken := newHost()
	broken.err = errors.New("ss does not answer")
	if _, err := OwnLogin(t.Context(), broken); !errors.Is(err, broken.err) || errors.Is(err, ErrNoConnection) {
		t.Errorf("OwnLogin without a list = %v", err)
	}
}

// ssAnswer runs ss: it always writes the same text.
type ssAnswer string

func (a ssAnswer) Run(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
	return platform.ExecResult{Stdout: string(a)}, nil
}

// Another account cannot attach its own connection to the SSH server through the name of
// its program.
func TestAForeignConnectionLeavesThePrivateLogin(t *testing.T) {
	t.Parallel()
	h := newHost()
	self := h.ssh(100, here(), there())
	h.add(900, 1, 1001, "pid=100")
	text := "0 0 " + here().String() + ":22 " + there().String() + ":50000 users:((\"sshd-session\",pid=101,fd=4),(\"sshd-session\",pid=100,fd=4))\n"
	for _, name := range []string{"pid=100", "x\",pid=100,fd=3"} {
		text += "0 0 " + here().String() + ":50001 " + elsewhere().String() + ":443 users:((\"" + name + "\",pid=900,fd=3))\n"
	}
	r := linux.ConnectionReader{Host: platform.HostReader{Runner: ssAnswer(text), CheckTool: func(string) error { return nil }}}
	var err error
	if h.connected, err = r.Connected(t.Context()); err != nil {
		t.Fatal(err)
	}
	own, err := systemSessions{r: h, pid: self}.Own(t.Context())
	if err != nil || own.Way != WayPrivateSSH || own.Connection.PID != 100 {
		t.Errorf("Own = %+v, %v, want process 100 over the private network", own, err)
	}
}

func TestAMachineThatDoesNotShowItsConnections(t *testing.T) {
	t.Parallel()
	h := newHost()
	h.err = errors.New("ss does not answer")
	s := systemSessions{r: h, pid: h.ssh(100, here(), there())}
	if _, err := s.Own(t.Context()); !errors.Is(err, h.err) {
		t.Errorf("Own = %v", err)
	}
	if _, err := s.Open(t.Context()); !errors.Is(err, h.err) {
		t.Errorf("Open = %v", err)
	}
}
