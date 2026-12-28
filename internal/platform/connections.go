package platform

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// ErrSocketList reports a list of connections that cannot be read.
var ErrSocketList = errors.New("the list of network connections cannot be read")

// RunningProcess is one process as the system describes it.
type RunningProcess struct {
	ProcessIdentity

	Parent int
	UID    int
	// Name is the name of the program without its folder. The system cuts a long
	// one off.
	Name string
	// Started orders the processes of one start of the machine.
	Started int64
	// NoMachineServer says that the process belongs to an installed NoMachine server.
	// The system proves that: no account without administrator rights can start such a
	// process with a program of its own.
	NoMachineServer bool
	// ScreenSharingServer says that the process is the Screen Sharing server of macOS,
	// run by the system. Everybody can give a program its name, but only an
	// administrator can run one with the account of the system.
	ScreenSharingServer bool
}

// ScreenSharingPort is the port on which the Screen Sharing server of macOS takes a
// connection.
const ScreenSharingPort = 5900

// ScreenSharingName is the name of the program of the Screen Sharing server of macOS.
const ScreenSharingName = "screensharingd"

// NoMachineAccount is the account that the installation of a NoMachine server makes for
// it. Nobody logs in with it.
const NoMachineAccount = "nx"

// NoMachinePrograms are the names of the programs of a NoMachine server that can hold a
// connection.
func NoMachinePrograms() []string { return []string{"nxd", "nxserver.bin", "nxnode.bin"} }

// NetworkConnection is one TCP connection that is open.
type NetworkConnection struct {
	Local, Remote netip.AddrPort
	// PIDs are the processes that hold it.
	PIDs []int
}

// ConnectionReader reads who is connected to the machine. It changes nothing and
// needs administrator rights, because the system shows the processes of others
// only then.
type ConnectionReader interface {
	Running(ctx context.Context) ([]RunningProcess, error)
	Connected(ctx context.Context) ([]NetworkConnection, error)
}

// ParseConnection reads the two ends of a connection.
func ParseConnection(local, remote string) (NetworkConnection, error) {
	near, err := ParseEndpoint(local)
	if err != nil {
		return NetworkConnection{}, err
	}
	far, err := ParseEndpoint(remote)
	if err != nil {
		return NetworkConnection{}, err
	}
	return NetworkConnection{Local: near, Remote: far}, nil
}

// ParseEndpoint reads an address and a port as ss and lsof write them. An IPv6
// address stands in brackets, and one of a single link has its interface after a %.
// An IPv4 address inside an IPv6 one becomes the IPv4 one. An error does not name the
// address, because people copy errors to others.
func ParseEndpoint(text string) (netip.AddrPort, error) {
	end := strings.LastIndexByte(text, ':')
	if end < 0 {
		return netip.AddrPort{}, fmt.Errorf("%w: an end has no port", ErrSocketList)
	}
	host := strings.TrimSuffix(strings.TrimPrefix(text[:end], "["), "]")
	port, err := netip.ParseAddrPort("[::]:" + text[end+1:])
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("%w: the port of an end is not a number", ErrSocketList)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		// An IPv4 socket that is bound to an interface: address%interface.
		if plain, _, ok := strings.Cut(host, "%"); ok {
			addr, err = netip.ParseAddr(plain)
		}
	}
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("%w: an end has no address that wskit knows", ErrSocketList)
	}
	return netip.AddrPortFrom(addr.Unmap(), port.Port()), nil
}
