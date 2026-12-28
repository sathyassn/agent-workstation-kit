package safetytimer

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// NewSessions returns the connections of this machine as r reads them. This
// program needs administrator rights.
//
//   - SSH is the process of sshd that holds one connection. The connection counts
//     as one over the private network when both its ends have an address of that
//     network. A login through the SSH server of the network client does not
//     belong to sshd and proves nothing, because it does not use the settings of
//     sshd.
//   - A program on the desktop does not say how the person sees that desktop. While
//     a remote desktop is connected, it belongs to the newest such connection, and
//     otherwise to the login at the machine.
func NewSessions(r platform.ConnectionReader) Sessions {
	return thisProgram(r)
}

type systemSessions struct {
	r   platform.ConnectionReader
	pid int
	// mac says that this is a Mac. The list of processes cannot say it, because
	// everybody can give a program the name of one of macOS.
	mac bool
}

func thisProgram(r platform.ConnectionReader) systemSessions {
	return systemSessions{r: r, pid: os.Getpid(), mac: runtime.GOOS == platform.Darwin}
}

// The programs that hold a connection. The system cuts a name after 15 or 16
// letters.
func isSSH(p platform.RunningProcess) bool {
	return p.UID == 0 && slices.Contains([]string{"sshd", "sshd-session", "sshd-auth"}, p.Name)
}

// isRemoteDesktop does not go by the name, because everybody can choose that. It is
// a process of a NoMachine server, or the Screen Sharing server of macOS.
func isRemoteDesktop(p platform.RunningProcess) bool {
	return p.NoMachineServer || p.ScreenSharingServer
}

// desktopConnection reports whether c is a connection that p takes from another
// machine. The Screen Sharing server takes them on its own port only; it also holds
// connections that it makes itself.
func desktopConnection(p platform.RunningProcess, c platform.NetworkConnection) bool {
	return !p.ScreenSharingServer || c.Local.Port() == platform.ScreenSharingPort
}

// isTextLogin is a login on a text console of Linux. macOS runs the same program
// for each window with a terminal.
func isTextLogin(p platform.RunningProcess) bool { return p.UID == 0 && p.Name == "login" }

// isDesktopLogin is a program that logged a person in at the screen of Linux.
func isDesktopLogin(p platform.RunningProcess) bool {
	return p.UID == 0 && slices.Contains([]string{"gdm-session-wor", "sddm-helper", "lightdm"}, p.Name)
}

// isMacLogin is the program that runs for each person at the screen of a Mac.
func isMacLogin(p platform.RunningProcess) bool { return p.Name == "loginwindow" }

// machineView is one look at the processes and connections.
type machineView struct {
	byPID   map[int]platform.RunningProcess
	all     []platform.RunningProcess
	network []platform.NetworkConnection
	mac     bool
}

func (s systemSessions) look(ctx context.Context) (machineView, error) {
	v := machineView{byPID: map[int]platform.RunningProcess{}, mac: s.mac}
	var err error
	// The connections come first. A process that begins after that has no
	// connection here, so it proves nothing.
	if v.network, err = s.r.Connected(ctx); err != nil {
		return v, fmt.Errorf("read the connections: %w", err)
	}
	if v.all, err = s.r.Running(ctx); err != nil {
		return v, fmt.Errorf("read the processes: %w", err)
	}
	for _, p := range v.all {
		v.byPID[p.PID] = p
	}
	return v, nil
}

// Login is how the person who started this program came in.
type Login struct {
	// Way can also be WayOther, such as for a login over a local network.
	Way Way
	// Local is the end of the connection at this machine. It is not valid for a
	// login at the machine itself, and also when the system does not show the
	// connection or shows several that it could be. Do not print it.
	Local netip.AddrPort
	// RemoteControl names a program for remote control that runs while the login
	// is at the screen. See Session.
	RemoteControl string
}

// OwnLogin finds the login that this program belongs to, as r reads the machine. It
// needs administrator rights. Without a connection the error is ErrNoConnection.
func OwnLogin(ctx context.Context, r platform.ConnectionReader) (Login, error) {
	return thisProgram(r).login(ctx)
}

func (s systemSessions) login(ctx context.Context) (Login, error) {
	own, local, err := s.find(ctx)
	if err != nil {
		return Login{}, err
	}
	return Login{Way: own.Way, Local: local, RemoteControl: own.RemoteControl}, nil
}

// Own finds the connection by the programs that started this one.
func (s systemSessions) Own(ctx context.Context) (Session, error) {
	own, _, err := s.find(ctx)
	return own, err
}

// find returns the connection of this program and its end at this machine.
func (s systemSessions) find(ctx context.Context) (own Session, local netip.AddrPort, err error) {
	v, err := s.look(ctx)
	if err != nil {
		return Session{}, local, err
	}
	self, ok := v.byPID[s.pid]
	if !ok {
		return Session{}, local, fmt.Errorf("%w: it is not in the list of processes", ErrNoConnection)
	}
	person := -1 // the account that owns the outermost program without administrator rights
	for p, seen := self, map[int]bool{}; !seen[p.PID]; {
		seen[p.PID] = true
		switch {
		case isSSH(p):
			own, local = v.ssh(p)
			return own, local, nil
		case isTextLogin(p) && !v.mac:
			return Session{Connection: p.ProcessIdentity, Way: WayConsole}, local, nil
		case p.UID != 0:
			person = p.UID
		}
		parent, ok := v.byPID[p.Parent]
		if !ok {
			break
		}
		p = parent
	}
	if login, ok := v.screenLogin(person); ok {
		if remote, end, ok := v.newestDesktop(); ok {
			return Session{Connection: remote.ProcessIdentity, Way: WayRemoteDesktop}, end, nil
		}
		// Somebody may see this screen from far away, over a connection that the
		// system did not show. wskit cannot tell, so it names the program.
		return Session{Connection: login.ProcessIdentity, Way: WayConsole, RemoteControl: v.remoteScreen()}, local, nil
	}
	return Session{}, local, ErrNoConnection
}

// Open lists every process that Own can ever return, also one without a
// connection. So a connection that the system did not show in time still counts as
// one from before the change.
func (s systemSessions) Open(ctx context.Context) ([]Session, error) {
	v, err := s.look(ctx)
	if err != nil {
		return nil, err
	}
	var out []Session
	for _, p := range v.all {
		var way Way
		switch {
		case isSSH(p):
			s, _ := v.ssh(p)
			way = s.Way
		case isRemoteDesktop(p):
			way = WayRemoteDesktop
		case isTextLogin(p), isDesktopLogin(p), isMacLogin(p):
			way = WayConsole
		default:
			continue
		}
		out = append(out, Session{Connection: p.ProcessIdentity, Way: way})
	}
	return out, nil
}

// ssh returns the connection of p and its end at this machine. Several processes of
// sshd hold the same one, and the outermost of them lives as long as the connection.
//
// The process of an administrator can also hold the tunnels of the login. A tunnel
// does not belong to an outer process. When that does not tell them apart, the end
// is not valid, and the way proves nothing unless it is the same for all.
func (v machineView) ssh(p platform.RunningProcess) (own Session, local netip.AddrPort) {
	own = Session{Connection: p.ProcessIdentity, Way: WayOther} // the system does not show it
	found, outer := false, false
	for _, c := range v.network {
		if !slices.Contains(c.PIDs, p.PID) {
			continue
		}
		way := WayOther
		if privateNetwork(c.Local.Addr()) && privateNetwork(c.Remote.Addr()) && c.Local.Addr() != c.Remote.Addr() {
			way = WayPrivateSSH
		}
		holder := v.outermost(p, c, isSSH)
		isOuter := holder.PID != p.PID
		switch {
		case !found, isOuter && !outer:
			own, local = Session{Connection: holder.ProcessIdentity, Way: way}, hereOf(c)
			found, outer = true, isOuter
		case outer && !isOuter: // a tunnel
		default:
			if local != hereOf(c) {
				local = netip.AddrPort{}
			}
			if own.Way != way {
				own.Way = WayOther
			}
		}
	}
	return own, local
}

// hereOf is the end of c at this machine.
func hereOf(c platform.NetworkConnection) netip.AddrPort {
	return netip.AddrPortFrom(c.Local.Addr(), c.Local.Port())
}

func (v machineView) outermost(p platform.RunningProcess, c platform.NetworkConnection, is func(platform.RunningProcess) bool) platform.RunningProcess {
	for range v.all {
		parent, ok := v.byPID[p.Parent]
		if !ok || !is(parent) || !slices.Contains(c.PIDs, parent.PID) {
			break
		}
		p = parent
	}
	return p
}

// newestDesktop is the connection of a remote desktop that was opened last, and its
// end at this machine. That end is not valid when its program holds several.
func (v machineView) newestDesktop() (newest platform.RunningProcess, local netip.AddrPort, found bool) {
	for _, c := range v.network {
		// Between the programs of the server, or from an account of this machine that
		// asks for its own address. Neither shows that somebody gets in from outside.
		if c.Remote.Addr().IsLoopback() || v.fromHere(c) {
			continue
		}
		for _, pid := range c.PIDs {
			p, ok := v.byPID[pid]
			if !ok || !isRemoteDesktop(p) || !desktopConnection(p, c) {
				continue
			}
			p = v.outermost(p, c, isRemoteDesktop)
			switch {
			case !found || p.Started > newest.Started:
				newest, found = p, true
				local = hereOf(c)
			case p.Started == newest.Started && local != hereOf(c):
				local = netip.AddrPort{}
			}
		}
	}
	return newest, local, found
}

// fromHere reports whether the other end of c is at this machine too. The system then
// lists that end as a connection of its own.
func (v machineView) fromHere(c platform.NetworkConnection) bool {
	return c.Remote.Addr() == c.Local.Addr() || slices.ContainsFunc(v.network, func(o platform.NetworkConnection) bool {
		return hereOf(o) == c.Remote && o.Remote == hereOf(c)
	})
}

// remoteScreen names a program that runs and can show this screen at another place:
// the Screen Sharing server of macOS, which launchd starts for a connection, or a
// program with the name of another such server. It is "" when none runs. A program
// that wskit does not know stays a limit that the preview names.
func (v machineView) remoteScreen() string {
	for _, p := range v.all {
		name := strings.ToLower(p.Name)
		if p.ScreenSharingServer || slices.ContainsFunc(remoteScreenStems(), func(stem string) bool { return strings.HasPrefix(name, stem) }) {
			return p.Name
		}
	}
	return ""
}

// remoteScreenStems begin the names of programs that show the screen at another
// place. The system cuts a long name off, so no stem is longer than 15 letters.
func remoteScreenStems() []string {
	return []string{
		// macOS: Screen Sharing and Remote Management
		"screensharingd", "ardagent", "applevncserver",
		// Linux desktops
		"gnome-remote-de", "xrdp", "x11vnc", "vino-server", "krfb", "wayvnc",
		// others for both
		"teamviewer", "anydesk", "rustdesk", "remoting_", "chrome-remote-d", "parsecd", "splashtop",
	}
}

// screenLogin is the login of the account uid at the screen.
func (v machineView) screenLogin(uid int) (platform.RunningProcess, bool) {
	if uid <= 0 {
		return platform.RunningProcess{}, false
	}
	for _, p := range v.all {
		if v.mac && isMacLogin(p) && p.UID == uid {
			return p, true
		}
		if login, ok := v.byPID[p.Parent]; ok && p.UID == uid && isDesktopLogin(login) {
			return login, true
		}
	}
	return platform.RunningProcess{}, false
}

// privateNetwork reports whether a is an address of the private network, which
// gives each machine one from the shared range for carriers and one of its own
// range.
func privateNetwork(a netip.Addr) bool {
	const sharedBits, ownBits = 10, 48
	shared := netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64}), sharedBits)
	own := netip.PrefixFrom(netip.AddrFrom16([16]byte{0xfd, 0x7a, 0x11, 0x5c, 0xa1, 0xe0}), ownBits)
	a = a.WithZone("")
	return shared.Contains(a) || own.Contains(a)
}
