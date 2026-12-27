package browsertunnel

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	lsofTool    = "/usr/sbin/lsof"
	netstatTool = "/usr/sbin/netstat"
	// tableTCP is a table of /proc/net and a word of netstat.
	tableTCP = "tcp"
	// networkIPv6 is a network of Go and a table of /proc/net.
	networkIPv6 = "tcp6"
	// stateListen is the word of lsof and of netstat.
	stateListen = "LISTEN"
)

// ErrListeners reports a list of sockets that the kit cannot read. It says nothing
// about what is open.
var ErrListeners = errors.New("browser-tunnel: cannot read the sockets of this machine")

// SocketProbe reads the sockets of this machine from its operating system. So nothing
// that the workstation sends can change an answer.
type SocketProbe interface {
	// Listeners are the addresses with their ports where the process pid listens. An
	// empty list without an error is certain: it listens nowhere.
	Listeners(ctx context.Context, pid int) ([]string, error)
	// Connections are the connections of this machine to port on a loopback address. It
	// is an error when the table does not show that somebody listens there, because then
	// it was not read right.
	Connections(ctx context.Context, port int) ([]Connection, error)
}

// Connection is one connection to the port of a tunnel, on this machine.
type Connection struct {
	// Peer is the end of the program that connected, such as the browser.
	Peer string
	// Live is false when the connection is over. The system keeps such a line for a
	// while.
	Live bool
}

// Listening is what a look at the sockets of ssh says.
type Listening int

// Answers of a look.
const (
	// ListeningUnknown means that the look itself failed.
	ListeningUnknown Listening = iota
	// ListeningNot means that ssh does not hold the port, or is gone.
	ListeningNot
	// ListeningOwn means that ssh holds the port on every address of the tunnel, and
	// nothing else.
	ListeningOwn
	// ListeningMore means that ssh also listens somewhere else.
	ListeningMore
)

// judge compares where ssh listens with what the tunnel is.
func (f Forward) judge(listeners []string) (Listening, error) {
	missing := map[string]bool{}
	for _, addr := range f.Listen {
		missing[FormatHostPort(addr, f.Port)] = true
	}
	own := len(missing)
	seen := 0
	for _, l := range listeners {
		first, wanted := missing[l]
		if !wanted {
			return ListeningMore, fmt.Errorf("%w: it also listens on %s", ErrOpensMore, strconv.QuoteToASCII(l))
		}
		if first {
			missing[l] = false
			seen++
		}
	}
	if seen < own {
		return ListeningNot, nil
	}
	return ListeningOwn, nil
}

// phase is where a socket stands in its life.
type phase int

const (
	phaseLive phase = iota
	phaseListens
	phaseOpening // nothing has come together yet
	phaseOver
)

// socket is one line of the table of the operating system.
type socket struct {
	here, there string // its own end and the other one
	phase       phase
	inode       string // only Linux
}

// connectionsTo picks the connections to port out of the whole table. A connection
// between two programs of this machine has a line for each end, and both lines give the
// same Peer.
func connectionsTo(table []socket, port int) ([]Connection, error) {
	ours := []string{FormatHostPort(LoopbackIPv4, port), FormatHostPort(LoopbackIPv6, port)}
	open := false
	var found []Connection
	for _, s := range table {
		peer := ""
		switch {
		case slices.Contains(ours, s.here):
			peer = s.there
		case slices.Contains(ours, s.there):
			peer = s.here
		default:
			continue
		}
		switch s.phase {
		case phaseListens:
			open = true
		case phaseOpening:
		case phaseLive, phaseOver:
			found = append(found, Connection{Peer: peer, Live: s.phase == phaseLive})
		}
	}
	if !open {
		return nil, fmt.Errorf("%w: the list of connections does not show port %d of the tunnel", ErrListeners, port)
	}
	return found, nil
}

// MacProbe asks lsof and netstat.
type MacProbe struct {
	// Host runs them. The zero value is this machine.
	Host platform.HostReader
}

var _ SocketProbe = MacProbe{}

func (p MacProbe) run(ctx context.Context, argv ...string) (string, error) {
	res, err := p.Host.RunTool(ctx, argv...)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrListeners, err)
	}
	if res.ExitCode != 0 {
		detail, _, _ := strings.Cut(strings.TrimSpace(res.Stderr), "\n")
		return "", fmt.Errorf("%w: %s ended with %d. %s", ErrListeners, filepath.Base(argv[0]), res.ExitCode, strconv.QuoteToASCII(detail))
	}
	return res.Stdout, nil
}

// Listeners implements SocketProbe. It asks for all open files of the process and not
// only for its listeners. With nothing to show, lsof ends with 1 and says nothing, and it
// does the same when it could not look. The whole list is never empty.
func (p MacProbe) Listeners(ctx context.Context, pid int) ([]string, error) {
	out, err := p.run(ctx, lsofTool, "-nP", "-p", strconv.Itoa(pid), "-FfPnT")
	if err != nil {
		return nil, err
	}
	return parseLsof(out, pid)
}

// parseLsof reads lines that begin with the kind of what they say: p for the process, f
// for one of its files, and P, n and T for the protocol, the address and the state of
// that file.
func parseLsof(out string, pid int) ([]string, error) {
	fail := func(what string) ([]string, error) { return nil, fmt.Errorf("%w: lsof %s", ErrListeners, what) }
	type file struct{ protocol, name, state string }
	var files []file
	numbered, process := false, false
	for _, line := range splitLines(out) {
		if line == "" {
			continue
		}
		kind, value := line[0], line[1:]
		if kind == 'p' {
			if process || value != strconv.Itoa(pid) {
				return fail("named another process")
			}
			process = true
			continue
		}
		if kind == 'f' {
			_, err := strconv.Atoi(value)
			numbered = numbered || err == nil
			files = append(files, file{})
			continue
		}
		if len(files) == 0 {
			return fail("wrote a line that belongs to no file")
		}
		last := &files[len(files)-1]
		switch kind {
		case 'P':
			last.protocol = value
		case 'n':
			last.name = value
		case 'T':
			if state, ok := strings.CutPrefix(value, "ST="); ok {
				last.state = state
			}
		}
	}
	if !process || !numbered {
		return fail("did not list the open files of ssh")
	}
	var listeners []string
	for _, f := range files {
		switch {
		case f.protocol != "TCP":
		case f.state == "":
			return fail("gave no state for a connection")
		case f.state == stateListen && f.name == "":
			return fail("gave no address for an open port")
		case f.state == stateListen:
			listeners = append(listeners, f.name)
		}
	}
	return listeners, nil
}

// Connections implements SocketProbe. lsof does not show a connection that is over, so
// this asks netstat.
func (p MacProbe) Connections(ctx context.Context, port int) ([]Connection, error) {
	out, err := p.run(ctx, netstatTool, "-an", "-p", tableTCP)
	if err != nil {
		return nil, err
	}
	var table []socket
	for _, line := range splitLines(out) {
		f := strings.Fields(line)
		if len(f) == 0 || !strings.HasPrefix(f[0], tableTCP) {
			continue
		}
		if len(f) < 6 {
			return nil, fmt.Errorf("%w: a line of netstat has %d fields", ErrListeners, len(f))
		}
		table = append(table, socket{here: netstatAddress(f[3]), there: netstatAddress(f[4]), phase: netstatPhase(f[5])})
	}
	return connectionsTo(table, port)
}

// netstatAddress turns ADDRESS.PORT into the form of Go.
func netstatAddress(text string) string {
	i := strings.LastIndexByte(text, '.')
	if i < 0 {
		return text
	}
	return net.JoinHostPort(text[:i], text[i+1:])
}

// netstatPhase counts a state that it does not know as live, so that the tunnel stays.
func netstatPhase(state string) phase {
	switch state {
	case stateListen:
		return phaseListens
	case "SYN_SENT", "SYN_RCVD":
		return phaseOpening
	case "TIME_WAIT", "CLOSED":
		return phaseOver
	}
	return phaseLive
}

// ProcProbe reads /proc, on Linux.
type ProcProbe struct {
	// Root is /proc, or a folder in tests.
	Root string
}

var _ SocketProbe = ProcProbe{}

func (p ProcProbe) root() string {
	if p.Root == "" {
		return "/proc"
	}
	return p.Root
}

// Listeners implements SocketProbe.
func (p ProcProbe) Listeners(_ context.Context, pid int) ([]string, error) {
	dir := filepath.Join(p.root(), strconv.Itoa(pid))
	entries, err := os.ReadDir(filepath.Join(dir, "fd"))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrListeners, err)
	}
	held := map[string]bool{}
	for _, e := range entries {
		link, err := os.Readlink(filepath.Join(dir, "fd", e.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue // closed since
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrListeners, err)
		}
		if inode, ok := strings.CutPrefix(link, "socket:["); ok {
			held[strings.TrimSuffix(inode, "]")] = true
		}
	}
	table, err := procTable(filepath.Join(dir, "net"))
	if err != nil {
		return nil, err
	}
	var listeners []string
	for _, s := range table {
		if s.phase == phaseListens && held[s.inode] {
			listeners = append(listeners, s.here)
		}
	}
	return listeners, nil
}

// Connections implements SocketProbe.
func (p ProcProbe) Connections(_ context.Context, port int) ([]Connection, error) {
	table, err := procTable(filepath.Join(p.root(), "net"))
	if err != nil {
		return nil, err
	}
	return connectionsTo(table, port)
}

// procTable reads the TCP sockets out of a folder like /proc/net.
func procTable(dir string) ([]socket, error) {
	var table []socket
	for _, name := range []string{tableTCP, networkIPv6} {
		data, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // the path is built from the proc root
		if errors.Is(err, os.ErrNotExist) && name == networkIPv6 {
			continue // a machine without IPv6
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrListeners, err)
		}
		for i, line := range splitLines(string(data)) {
			f := strings.Fields(line)
			if i == 0 || len(f) == 0 {
				continue
			}
			if len(f) < 10 {
				return nil, fmt.Errorf("%w: a line of %s has %d fields", ErrListeners, name, len(f))
			}
			here, err := procAddress(f[1])
			if err != nil {
				return nil, err
			}
			there, err := procAddress(f[2])
			if err != nil {
				return nil, err
			}
			table = append(table, socket{here: here, there: there, phase: procPhase(f[3]), inode: f[9]})
		}
	}
	return table, nil
}

// procPhase reads the number of a state. One that it does not know counts as live, so
// that the tunnel stays.
func procPhase(state string) phase {
	switch state {
	case "0A":
		return phaseListens
	case "02", "03", "0C": // SYN_SENT, SYN_RECV, NEW_SYN_RECV
		return phaseOpening
	case "06", "07": // TIME_WAIT, CLOSE
		return phaseOver
	}
	return phaseLive
}

// procAddress reads an address of /proc/net/tcp: groups of four bytes, each with the
// last byte first, and the port.
func procAddress(text string) (string, error) {
	host, number, _ := strings.Cut(text, ":")
	raw, err := hex.DecodeString(host)
	port, portErr := strconv.ParseUint(number, 16, 16)
	if err != nil || portErr != nil || (len(raw) != net.IPv4len && len(raw) != net.IPv6len) {
		return "", fmt.Errorf("%w: address %q", ErrListeners, text)
	}
	for i := 0; i < len(raw); i += 4 {
		raw[i], raw[i+1], raw[i+2], raw[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
	}
	return net.JoinHostPort(net.IP(raw).String(), strconv.FormatUint(port, 10)), nil
}
